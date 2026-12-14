package live

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// An avatar pack is a folder with an avatar.json that names its pictures:
//
//	{
//	  "idle": "idle.mp4",          // shown while not talking: a looping clip or a still picture
//	  "talk": "talk.mp4",          // shown while talking (optional; else idle)
//	  "mouth": {                   // mouth pictures pasted while talking (optional), closed first
//	    "x": 600, "y": 410,        // where their top-left corner goes, in the idle picture's pixels
//	    "frames": ["mouth0.png", "mouth1.png", "mouth2.png"],
//	    "thresholds_db": [-26, -12] // optional: dB under the voice's loud parts that open it one more step
//	  },
//	  "align": true,               // move the talk clip so its head is where idle's is (default true)
//	  "max_seconds": 10            // the most of each clip kept in memory (default 10)
//	}
//
// Every frame is decoded into memory before the avatar is used, so switching costs nothing while streaming and
// a broken file is found before it is on air.
type AvatarSpec struct {
	Name       string     `json:"name,omitempty"`
	Idle       string     `json:"idle"`
	Talk       string     `json:"talk,omitempty"`
	Mouth      *MouthSpec `json:"mouth,omitempty"`
	Align      *bool      `json:"align,omitempty"`
	MaxSeconds float64    `json:"max_seconds,omitempty"`
}

// MouthSpec places the mouth pictures.
type MouthSpec struct {
	X            int       `json:"x"`
	Y            int       `json:"y"`
	Frames       []string  `json:"frames"`
	ThresholdsDB []float64 `json:"thresholds_db,omitempty"`
}

// AvatarFile is the name of a pack's description.
const AvatarFile = "avatar.json"

// MaxAvatarBytes caps the memory an avatar's frames take.
const MaxAvatarBytes = 1536 << 20

// ReadAvatarSpec reads dir/avatar.json.
func ReadAvatarSpec(dir string) (AvatarSpec, error) {
	var s AvatarSpec
	b, err := os.ReadFile(filepath.Join(dir, AvatarFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, fmt.Errorf("%s has no %s; it needs at least {\"idle\": \"idle.mp4\"}", dir, AvatarFile)
		}
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s: %w", filepath.Join(dir, AvatarFile), err)
	}
	if s.Idle == "" {
		return s, fmt.Errorf("%s: \"idle\" is missing; it names the picture or clip shown while not talking", filepath.Join(dir, AvatarFile))
	}
	if s.Mouth != nil && len(s.Mouth.Frames) < 2 {
		return s, fmt.Errorf("%s: \"mouth\" needs at least two frames, closed first", filepath.Join(dir, AvatarFile))
	}
	if s.Mouth != nil && len(s.Mouth.ThresholdsDB) > 0 && len(s.Mouth.ThresholdsDB) != len(s.Mouth.Frames)-1 {
		return s, fmt.Errorf("%s: \"thresholds_db\" needs one value fewer than \"frames\"", filepath.Join(dir, AvatarFile))
	}
	return s, nil
}

// Finding is one line of an avatar check.
type Finding struct {
	Level string // ok, note, warning, problem
	Text  string
}

// Avatar is a pack decoded at the stream's size.
type Avatar struct {
	Name       string
	W, H       int
	Idle, Talk *clip
	Mouth      []*patch
	Thresholds []float64
	Bytes      int64
	Findings   []Finding
}

type yuv [3]float64

type rect struct{ x, y, w, h int }

type clip struct {
	file       string
	frames     [][]byte
	srcW, srcH int
	fit        rect
	bg         yuv
	flat       bool // the corners are one colour
	anchorX    int
	anchorY    int
	anchored   bool
	truncated  bool
}

// patch is a mouth picture with its alpha, placed on the stream's frame.
type patch struct {
	x, y, w, h int
	y_, u, v   []byte
	a          []byte
}

func (a *Avatar) add(level, format string, args ...any) {
	a.Findings = append(a.Findings, Finding{level, fmt.Sprintf(format, args...)})
}

// Problems are the findings that stop the avatar from being used.
func (a *Avatar) Problems() []string {
	var p []string
	for _, f := range a.Findings {
		if f.Level == "problem" {
			p = append(p, f.Text)
		}
	}
	return p
}

// LoadAvatar decodes the pack in dir for a w by h stream at fps, checking it on the way. It returns an error only
// when the pack cannot be read at all; what is wrong with it is in Findings, and Problems() says whether it can
// be used.
func LoadAvatar(ctx context.Context, bin, dir string, w, h, fps int) (*Avatar, error) {
	spec, err := ReadAvatarSpec(dir)
	if err != nil {
		return nil, err
	}
	a := &Avatar{Name: spec.Name, W: w, H: h}
	if a.Name == "" {
		a.Name = filepath.Base(filepath.Clean(dir))
	}
	maxSec := spec.MaxSeconds
	if maxSec <= 0 {
		maxSec = 10
	}
	budget := int64(MaxAvatarBytes)
	load := func(role, file string) *clip {
		path := filepath.Join(dir, file)
		c, err := loadClip(ctx, bin, path, w, h, fps, maxSec, &budget)
		if err != nil {
			a.add("problem", "%s %s: %v", role, file, err)
			return nil
		}
		secs := float64(len(c.frames)) / float64(fps)
		kind := fmt.Sprintf("%d frames, %.1f s", len(c.frames), secs)
		if len(c.frames) == 1 {
			kind = "a still picture"
		}
		a.add("ok", "%s %s: %dx%d, %s, all of it decodes", role, file, c.srcW, c.srcH, kind)
		if c.truncated {
			a.add("warning", "%s %s is longer than %.0f s; only the first %.0f s loop (max_seconds)", role, file, maxSec, maxSec)
		}
		if c.srcW*h != c.srcH*w {
			a.add("note", "%s %s is not %dx%d's shape; the sides are filled with its background colour", role, file, w, h)
		}
		if c.srcW < w && c.srcH < h {
			a.add("warning", "%s %s is smaller than the stream (%dx%d) and is enlarged, so it may look soft", role, file, w, h)
		}
		if !c.flat {
			a.add("warning", "%s %s: its corners are not one colour, so the background is not flat; the head position cannot be measured well", role, file)
		}
		if c.anchored {
			a.add("ok", "%s %s: head top at (%d, %d)", role, file, c.anchorX, c.anchorY)
		} else {
			a.add("warning", "%s %s: no figure found against the background, so its head position is unknown", role, file)
		}
		a.Bytes += int64(len(c.frames)) * int64(len(c.frames[0]))
		return c
	}
	a.Idle = load("idle", spec.Idle)
	if spec.Talk != "" {
		a.Talk = load("talk", spec.Talk)
	}
	if a.Idle != nil && a.Talk != nil {
		if a.Idle.srcW != a.Talk.srcW || a.Idle.srcH != a.Talk.srcH {
			a.add("warning", "idle is %dx%d but talk is %dx%d; the switch will jump unless they match", a.Idle.srcW, a.Idle.srcH, a.Talk.srcW, a.Talk.srcH)
		}
		if a.Idle.flat && a.Talk.flat && colourDistance(a.Idle.bg, a.Talk.bg) > 12 {
			a.add("warning", "idle and talk have different background colours, which will show at every switch")
		}
		align := spec.Align == nil || *spec.Align
		switch {
		case !align:
			a.add("note", "align is off, so talk is shown where it is")
		case a.Idle.anchored && a.Talk.anchored:
			dx := even(a.Idle.anchorX - a.Talk.anchorX)
			dy := even(a.Idle.anchorY - a.Talk.anchorY)
			if dx == 0 && dy == 0 {
				a.add("ok", "idle and talk already have their heads in the same place")
			} else {
				a.Talk.shift(dx, dy, w, h)
				a.add("ok", "moved talk by (%d, %d) so its head is where idle's is", dx, dy)
				if abs(dx) > w/10 || abs(dy) > h/10 {
					a.add("warning", "that is a large move; check that idle and talk show the figure the same way")
				}
			}
		default:
			a.add("warning", "idle and talk could not be lined up, since a head position is unknown")
		}
	}
	if spec.Mouth != nil && a.Idle != nil {
		a.loadMouth(ctx, bin, dir, spec.Mouth)
	}
	if a.Bytes > 0 {
		a.add("ok", "%d MB of frames in memory", a.Bytes>>20)
	}
	return a, nil
}

func (a *Avatar) loadMouth(ctx context.Context, bin, dir string, m *MouthSpec) {
	fit := a.Idle.fit
	sx := float64(fit.w) / float64(a.Idle.srcW)
	sy := float64(fit.h) / float64(a.Idle.srcH)
	var pw0, ph0 int
	for i, f := range m.Frames {
		path := filepath.Join(dir, f)
		pw, ph, err := probeSize(ctx, bin, path)
		if err != nil {
			a.add("problem", "mouth %s: %v", f, err)
			return
		}
		if i == 0 {
			pw0, ph0 = pw, ph
		} else if pw != pw0 || ph != ph0 {
			a.add("problem", "mouth %s is %dx%d but %s is %dx%d; the mouth frames must be one size", f, pw, ph, m.Frames[0], pw0, ph0)
			return
		}
		if m.X < 0 || m.Y < 0 || m.X+pw > a.Idle.srcW || m.Y+ph > a.Idle.srcH {
			a.add("problem", "mouth %s at (%d, %d), %dx%d, goes outside the %dx%d idle picture", f, m.X, m.Y, pw, ph, a.Idle.srcW, a.Idle.srcH)
			return
		}
		p := &patch{
			x: even(fit.x + int(float64(m.X)*sx+0.5)),
			y: even(fit.y + int(float64(m.Y)*sy+0.5)),
			w: max(2, even(int(float64(pw)*sx+0.5))),
			h: max(2, even(int(float64(ph)*sy+0.5))),
		}
		if p.x+p.w > a.W {
			p.w = even(a.W - p.x)
		}
		if p.y+p.h > a.H {
			p.h = even(a.H - p.y)
		}
		raw, err := decodeRaw(ctx, bin, path, fmt.Sprintf("scale=%d:%d,format=yuva420p", p.w, p.h), "yuva420p", p.w*p.h*5/2, 1)
		if err != nil || len(raw) == 0 {
			if err == nil {
				err = errors.New("no picture in it")
			}
			a.add("problem", "mouth %s: %v", f, err)
			return
		}
		b := raw[0]
		ys, cs := p.w*p.h, p.w*p.h/4
		p.y_, p.u, p.v, p.a = b[:ys], b[ys:ys+cs], b[ys+cs:ys+2*cs], b[ys+2*cs:]
		a.Mouth = append(a.Mouth, p)
	}
	opaque := true
	for _, v := range a.Mouth[0].a {
		if v < 250 {
			opaque = false
			break
		}
	}
	if opaque {
		a.add("note", "the mouth pictures have no transparency, so each is pasted as a full rectangle")
	}
	a.Thresholds = m.ThresholdsDB
	if len(a.Thresholds) == 0 {
		a.Thresholds = DefaultThresholds(len(a.Mouth))
	}
	a.add("ok", "%d mouth frames, %dx%d, at (%d, %d) on the stream; open one step at %s dB under the voice's loud parts",
		len(a.Mouth), a.Mouth[0].w, a.Mouth[0].h, a.Mouth[0].x, a.Mouth[0].y, joinFloats(a.Thresholds))
}

func joinFloats(f []float64) string {
	s := make([]string, len(f))
	for i, v := range f {
		s[i] = strconv.FormatFloat(v, 'f', -1, 64)
	}
	return strings.Join(s, ", ")
}

// loadClip decodes every frame of file (at most maxSec) fitted to w by h, with the sides filled with its own
// background colour, and measures where the figure's head is.
func loadClip(ctx context.Context, bin, file string, w, h, fps int, maxSec float64, budget *int64) (*clip, error) {
	sw, sh, err := probeSize(ctx, bin, file)
	if err != nil {
		return nil, err
	}
	c := &clip{file: file, srcW: sw, srcH: sh}
	scale := min(float64(w)/float64(sw), float64(h)/float64(sh))
	c.fit.w = min(w, max(2, even(int(float64(sw)*scale+0.5))))
	c.fit.h = min(h, max(2, even(int(float64(sh)*scale+0.5))))
	c.fit.x, c.fit.y = even((w-c.fit.w)/2), even((h-c.fit.h)/2)
	maxFrames := max(1, int(maxSec*float64(fps)))
	frameBytes := w * h * 3 / 2
	if int64(maxFrames)*int64(frameBytes) > *budget {
		maxFrames = int(*budget / int64(frameBytes))
		if maxFrames < 1 {
			return nil, errors.New("no memory left for its frames")
		}
	}
	filter := fmt.Sprintf("fps=%d,scale=%d:%d:flags=bicubic,format=yuv420p", fps, c.fit.w, c.fit.h)
	raw, err := decodeRaw(ctx, bin, file, filter, "yuv420p", c.fit.w*c.fit.h*3/2, maxFrames+1)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("ffmpeg gave no frames")
	}
	if len(raw) > maxFrames {
		raw, c.truncated = raw[:maxFrames], true
	}
	c.bg, c.flat = cornerColour(raw[0], c.fit.w, c.fit.h)
	for _, r := range raw {
		f := make([]byte, frameBytes)
		fill(f, w, h, c.bg)
		place(f, w, h, r, c.fit)
		c.frames = append(c.frames, f)
	}
	*budget -= int64(len(c.frames)) * int64(frameBytes)
	c.measure(w, h)
	return c, nil
}

// measure finds the top of the figure's head (the median over a few frames), against the background colour.
func (c *clip) measure(w, h int) {
	var xs, ys []int
	step := max(1, len(c.frames)/5)
	for i := 0; i < len(c.frames); i += step {
		if x, y, ok := headTop(c.frames[i], w, h, c.bg); ok {
			xs, ys = append(xs, x), append(ys, y)
		}
	}
	if len(xs) == 0 {
		return
	}
	sort.Ints(xs)
	sort.Ints(ys)
	c.anchorX, c.anchorY, c.anchored = xs[len(xs)/2], ys[len(ys)/2], true
}

// shift moves every frame by dx, dy (even), filling what is uncovered with the background colour.
func (c *clip) shift(dx, dy, w, h int) {
	tmp := make([]byte, len(c.frames[0]))
	for _, f := range c.frames {
		fill(tmp, w, h, c.bg)
		place(tmp, w, h, f, rect{dx, dy, w, h})
		copy(f, tmp)
	}
	c.anchorX += dx
	c.anchorY += dy
}

// headTop is the topmost part of whatever differs from bg: its middle x and its top y.
func headTop(f []byte, w, h int, bg yuv) (int, int, bool) {
	cw, ch := w/2, h/2
	ys, us, vs := f[:w*h], f[w*h:w*h+cw*ch], f[w*h+cw*ch:]
	minRow := max(3, cw/200)
	fg := func(cx, cy int) bool {
		y := float64(ys[2*cy*w+2*cx])
		u := float64(us[cy*cw+cx])
		v := float64(vs[cy*cw+cx])
		return absf(y-bg[0]) > 24 || absf(u-bg[1]) > 14 || absf(v-bg[2]) > 14
	}
	top, bottom := -1, -1
	for cy := 0; cy < ch; cy++ {
		n := 0
		for cx := 0; cx < cw; cx++ {
			if fg(cx, cy) {
				n++
			}
		}
		if n >= minRow {
			if top < 0 {
				top = cy
			}
			bottom = cy
		}
	}
	if top < 0 {
		return 0, 0, false
	}
	band := max(2, (bottom-top)/10)
	sum, n := 0, 0
	for cy := top; cy <= min(ch-1, top+band); cy++ {
		for cx := 0; cx < cw; cx++ {
			if fg(cx, cy) {
				sum += cx
				n++
			}
		}
	}
	return 2 * sum / max(1, n), 2 * top, true
}

// cornerColour is the average colour of the four corners, and whether they agree.
func cornerColour(f []byte, w, h int) (yuv, bool) {
	cw, ch := w/2, h/2
	b := min(4, cw, ch)
	var cs [4]yuv
	for i, o := range [4][2]int{{0, 0}, {cw - b, 0}, {0, ch - b}, {cw - b, ch - b}} {
		var s yuv
		for y := 0; y < b; y++ {
			for x := 0; x < b; x++ {
				cx, cy := o[0]+x, o[1]+y
				s[0] += float64(f[2*cy*w+2*cx])
				s[1] += float64(f[w*h+cy*cw+cx])
				s[2] += float64(f[w*h+cw*ch+cy*cw+cx])
			}
		}
		n := float64(b * b)
		cs[i] = yuv{s[0] / n, s[1] / n, s[2] / n}
	}
	var avg yuv
	for _, c := range cs {
		for k := range avg {
			avg[k] += c[k] / 4
		}
	}
	flat := true
	for _, c := range cs {
		if colourDistance(c, avg) > 12 {
			flat = false
		}
	}
	return avg, flat
}

func colourDistance(a, b yuv) float64 {
	return max(absf(a[0]-b[0]), absf(a[1]-b[1]), absf(a[2]-b[2]))
}

// fill paints a w by h yuv420p frame one colour.
func fill(f []byte, w, h int, c yuv) {
	ys := w * h
	cs := ys / 4
	y, u, v := byte(c[0]+0.5), byte(c[1]+0.5), byte(c[2]+0.5)
	for i := 0; i < ys; i++ {
		f[i] = y
	}
	for i := 0; i < cs; i++ {
		f[ys+i] = u
		f[ys+cs+i] = v
	}
}

// place copies the r.w by r.h yuv420p picture src into the w by h frame dst at r.x, r.y (even), clipped.
func place(dst []byte, w, h int, src []byte, r rect) {
	sw, sh := r.w, r.h
	for plane := 0; plane < 3; plane++ {
		div := 1
		if plane > 0 {
			div = 2
		}
		dW, dH, sW, sH := w/div, h/div, sw/div, sh/div
		dOff, sOff := 0, 0
		if plane > 0 {
			dOff = w*h + (plane-1)*(w/2)*(h/2)
			sOff = sw*sh + (plane-1)*(sw/2)*(sh/2)
		}
		ox, oy := r.x/div, r.y/div
		x0, x1 := max(0, ox), min(dW, ox+sW)
		if x0 >= x1 {
			continue
		}
		for sy := 0; sy < sH; sy++ {
			dy := oy + sy
			if dy < 0 || dy >= dH {
				continue
			}
			copy(dst[dOff+dy*dW+x0:dOff+dy*dW+x1], src[sOff+sy*sW+(x0-ox):sOff+sy*sW+(x1-ox)])
		}
	}
}

// blend pastes the patch onto the w by h yuv420p frame f, through its alpha.
func blend(f []byte, w, h int, p *patch) {
	for y := 0; y < p.h && p.y+y < h; y++ {
		row := (p.y + y) * w
		for x := 0; x < p.w && p.x+x < w; x++ {
			a := int(p.a[y*p.w+x])
			if a == 0 {
				continue
			}
			i := row + p.x + x
			f[i] = byte((int(f[i])*(255-a) + int(p.y_[y*p.w+x])*a + 127) / 255)
		}
	}
	cw := w / 2
	pcw := p.w / 2
	us, vs := w*h, w*h+cw*(h/2)
	for y := 0; y < p.h/2 && p.y/2+y < h/2; y++ {
		for x := 0; x < pcw && p.x/2+x < cw; x++ {
			a := int(p.a[2*y*p.w+2*x])
			if a == 0 {
				continue
			}
			i := (p.y/2+y)*cw + p.x/2 + x
			j := y*pcw + x
			f[us+i] = byte((int(f[us+i])*(255-a) + int(p.u[j])*a + 127) / 255)
			f[vs+i] = byte((int(f[vs+i])*(255-a) + int(p.v[j])*a + 127) / 255)
		}
	}
}

// probeSize reads a picture's size from the header of a PGM that ffmpeg makes of its first frame.
func probeSize(ctx context.Context, bin, file string) (int, int, error) {
	if _, err := os.Stat(file); err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-nostdin", "-loglevel", "error", "-i", file,
		"-frames:v", "1", "-f", "image2pipe", "-c:v", "pgm", "-pix_fmt", "gray", "pipe:1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, fmt.Errorf("ffmpeg cannot read it: %s", firstNonEmpty(strings.TrimSpace(stderr.String()), err.Error()))
	}
	f := strings.Fields(string(out[:min(len(out), 64)]))
	if len(f) < 3 || f[0] != "P5" {
		return 0, 0, errors.New("it has no picture")
	}
	w, err1 := strconv.Atoi(f[1])
	h, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, errors.New("it has no picture")
	}
	return w, h, nil
}

// decodeRaw decodes up to n frames of file through filter into raw frames of size bytes.
func decodeRaw(ctx context.Context, bin, file, filter, pixFmt string, size, n int) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-nostdin", "-loglevel", "error", "-i", file, "-an",
		"-vf", filter, "-frames:v", strconv.Itoa(n), "-f", "rawvideo", "-pix_fmt", pixFmt, "pipe:1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(out, 1<<20)
	var frames [][]byte
	for len(frames) < n {
		f := make([]byte, size)
		if _, err := io.ReadFull(r, f); err != nil {
			break
		}
		frames = append(frames, f)
	}
	io.Copy(io.Discard, r)
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("ffmpeg could not decode all of it: %s", firstNonEmpty(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return frames, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

func even(v int) int {
	if v < 0 {
		return -((-v) &^ 1)
	}
	return v &^ 1
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func absf(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// AvatarDir is where the avatar in use is kept.
func (d Dir) AvatarDir() string { return d.path("avatar") }

// InstallAvatar copies the pack in src (the files avatar.json names, and avatar.json) in as the avatar in use.
func (d Dir) InstallAvatar(src string) error {
	spec, err := ReadAvatarSpec(src)
	if err != nil {
		return err
	}
	if spec.Name == "" {
		spec.Name = filepath.Base(filepath.Clean(src))
	}
	tmp, err := os.MkdirTemp(string(d), ".avatar-")
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
		}
	}()
	copyIn := func(name, file string) (string, error) {
		dst := name + strings.ToLower(filepath.Ext(file))
		return dst, copyAtomic(filepath.Join(src, file), filepath.Join(tmp, dst))
	}
	if spec.Idle, err = copyIn("idle", spec.Idle); err != nil {
		return err
	}
	if spec.Talk != "" {
		if spec.Talk, err = copyIn("talk", spec.Talk); err != nil {
			return err
		}
	}
	if spec.Mouth != nil {
		m := *spec.Mouth
		m.Frames = append([]string(nil), m.Frames...)
		for i, f := range m.Frames {
			if m.Frames[i], err = copyIn(fmt.Sprintf("mouth%d", i), f); err != nil {
				return err
			}
		}
		spec.Mouth = &m
	}
	b, _ := json.MarshalIndent(spec, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, AvatarFile), append(b, '\n'), 0o600); err != nil {
		return err
	}
	old := d.path(".avatar-old")
	os.RemoveAll(old)
	if err := os.Rename(d.AvatarDir(), old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, d.AvatarDir()); err != nil {
		os.Rename(old, d.AvatarDir())
		return err
	}
	ok = true
	os.RemoveAll(old)
	return nil
}

// ClearAvatar goes back to the picture set with "image".
func (d Dir) ClearAvatar() error { return os.RemoveAll(d.AvatarDir()) }

// AvatarLabel is the name of the avatar in use, or "".
func (d Dir) AvatarLabel() string {
	s, err := ReadAvatarSpec(d.AvatarDir())
	if err != nil {
		return ""
	}
	return s.Name
}
