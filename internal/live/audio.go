package live

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"time"

	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
)

// chunk is 20 ms of s16le 48 kHz stereo, the step of the audio clock.
const chunk = ffmpeg.PCMRate / 50 * ffmpeg.PCMChannels * 2

const (
	speechAhead  = 64 << 20   // how much of a sound is decoded ahead (about six minutes); shorter ones whole
	readyBytes   = chunk * 10 // a sound starts once 200 ms of it are decoded, or all of it
	fadeChunks   = 3          // an interrupted sound fades out over 60 ms
	holdChunks   = 15         // talking lasts 300 ms past the end of a sound, so lines in a row do not flicker
	duckPreroll  = 6          // with music playing, a sound waits 120 ms while the music goes down
	startTimeout = 10 * time.Second
	stallTimeout = 2 * time.Second
	bgmAhead     = chunk * 50 // one second of music
)

// BGMSettings is how the background music plays.
type BGMSettings struct {
	Name   string  `json:"name"`
	Volume float64 `json:"volume"` // 0..1 of full
	Duck   float64 `json:"duck"`   // the share of Volume kept while talking, 0..1
}

// DefaultBGM is music at 30% that goes down to a quarter of that while talking.
var DefaultBGM = BGMSettings{Volume: 0.3, Duck: 0.25}

// voice is the sound being spoken.
type voice struct {
	src      *pcmSource
	name     string
	label    string
	caption  string // the caption it set, to take away again when it ends
	playing  bool
	wait     int // chunks of silence before it starts, while the music goes down
	fade     int // chunks of fade-out left; 0 when not fading
	created  time.Time
	finished bool
}

// audioEngine writes 20 ms of sound every 20 ms: the queue's sounds by priority, each decoded ahead so that the
// next one starts at once, mixed over the background music, which goes down while talking. It also works out
// how open the mouth is from the loudness of the sound, for the picture.
type audioEngine struct {
	ctx   context.Context
	d     Dir
	bin   string
	st    *keeper
	stage *stage
	logf  func(string, ...any)

	cur  *voice
	next *pcmSource // the next sound in the queue, decoded ahead

	bgm      *pcmSource
	bgmSet   BGMSettings
	bgmStamp string
	bgmRetry time.Time
	bgmGain  float64

	hold   int
	mode   string
	meter  mouthMeter
	queue  []string
	speech []byte
	music  []byte
}

func newAudioEngine(ctx context.Context, d Dir, bin string, st *keeper, sg *stage, logf func(string, ...any)) *audioEngine {
	return &audioEngine{ctx: ctx, d: d, bin: bin, st: st, stage: sg, logf: logf, mode: "idle",
		speech: make([]byte, chunk), music: make([]byte, chunk)}
}

func (a *audioEngine) close() {
	if a.cur != nil {
		a.cur.src.close()
	}
	if a.next != nil {
		a.next.close()
	}
	if a.bgm != nil {
		a.bgm.close()
	}
	a.stage.talking.Store(false)
	a.stage.mouth.Store(0)
}

// run is the audio clock; lastWrite is set after every write, for the watchdog.
func (a *audioEngine) run(w io.Writer, lastWrite *atomic.Int64) {
	defer a.close()
	out := make([]byte, chunk)
	start := time.Now()
	for n := int64(0); ; n++ {
		due := start.Add(time.Duration(n) * 20 * time.Millisecond)
		if wait := time.Until(due); wait > 0 {
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(wait):
			}
		} else if a.ctx.Err() != nil {
			return
		}
		a.step(n, out)
		if _, err := w.Write(out); err != nil {
			return
		}
		lastWrite.Store(time.Now().UnixNano())
	}
}

// step makes the next 20 ms in out.
func (a *audioEngine) step(n int64, out []byte) {
	changed := false
	if n%2 == 0 {
		changed = a.checkSkip()
	}
	if n%5 == 0 || changed || a.cur == nil && a.next != nil {
		a.scan()
	}
	if n%50 == 0 {
		a.checkBGM()
	}

	clear(a.speech)
	speaking := a.speak()
	level := 0
	if speaking {
		level = a.meter.update(rmsDB(a.speech))
	} else {
		a.meter.reset()
	}
	if a.cur != nil && (a.cur.playing || a.cur.wait > 0) || speaking {
		a.hold = holdChunks
	} else if a.hold > 0 {
		a.hold--
	}
	talking := a.hold > 0
	a.stage.talking.Store(talking)
	a.stage.mouth.Store(int32(level))
	if mode := map[bool]string{true: "talking", false: "idle"}[talking]; mode != a.mode {
		a.mode = mode
		a.st.set(func(s *Status) { s.Mode = mode })
	}

	copy(out, a.speech)
	a.mixBGM(out, talking)
}

// checkSkip handles "skip", "idle" and interruptions: the sound playing fades out.
func (a *audioEngine) checkSkip() bool {
	req, keep := a.d.takeSkip()
	if !req || a.cur == nil || a.cur.fade > 0 || keep != "" && a.cur.name == keep {
		return req
	}
	if keep != "" {
		a.logf("interrupted %s for %s", a.cur.label, Label(keep))
	} else {
		a.logf("skipped %s", a.cur.label)
	}
	if a.cur.playing {
		a.cur.fade = fadeChunks
	} else {
		a.endVoice()
	}
	a.d.removeEntry(a.cur.name)
	return true
}

// scan reads the queue: it starts the first sound when nothing plays, and decodes the one after ahead.
func (a *audioEngine) scan() {
	a.queue, _ = a.d.Queue()
	curName := ""
	if a.cur != nil {
		curName = a.cur.name
	}
	head := ""
	for _, q := range a.queue {
		if q != curName {
			head = q
			break
		}
	}
	if a.next != nil && a.next.name != head {
		a.next.close() // cleared, or something more urgent came first
		a.next = nil
	}
	if a.cur == nil && head != "" {
		src := a.next
		a.next = nil
		if src == nil {
			src = a.decode(head)
		}
		a.cur = &voice{src: src, name: head, label: Label(head), created: time.Now()}
		return
	}
	if a.cur != nil && a.next == nil && head != "" {
		a.next = a.decode(head)
	}
}

func (a *audioEngine) decode(name string) *pcmSource {
	return startSource(a.ctx, a.bin, ffmpeg.PCMArgs(filepath.Join(a.d.QueueDir(), name)), name, speechAhead)
}

// speak fills a.speech from the current sound and says whether it holds sound.
func (a *audioEngine) speak() bool {
	v := a.cur
	if v == nil {
		return false
	}
	if !v.playing {
		if !v.src.ready(readyBytes) {
			if time.Since(v.created) > startTimeout {
				a.logf("%s did not start decoding within %s; dropping it", v.label, startTimeout)
				a.dropVoice()
			}
			return false
		}
		v.playing = true
		if a.bgm != nil && a.bgmGain > a.bgmSet.Volume*a.bgmSet.Duck+0.01 {
			v.wait = duckPreroll
		}
		a.meter.thresholds = a.stage.thresholds()
		a.meter.calibrate(v.src.peek(chunk * 500))
		if c, ok := a.d.QueueCaption(v.name); ok {
			if err := a.d.SetCaption(c); err == nil {
				v.caption = c
			}
		}
		a.logf("playing %s (%s)", v.label, PriorityOf(v.name))
		label := v.label
		a.st.set(func(s *Status) { s.NowPlaying = label })
	}
	if v.wait > 0 {
		v.wait--
		return false
	}
	k, done := v.src.take(a.speech)
	if v.fade > 0 {
		fadeOut(a.speech[:k], v.fade, fadeChunks)
		v.fade--
		if v.fade == 0 {
			a.dropVoice()
			return k > 0
		}
	}
	if done {
		total, err := v.src.result()
		switch {
		case total == 0 && err != nil:
			a.logf("could not play %s: %v", v.label, err)
		case total == 0:
			a.logf("could not play %s: %v", v.label, errNoSound)
		case err != nil:
			a.logf("%s ended early: %v", v.label, err)
		}
		a.d.removeEntry(v.name)
		a.endVoice()
		// Go straight on to the next sound, decoded ahead, so lines follow each other without a gap.
		if a.next != nil {
			if _, err := os.Stat(filepath.Join(a.d.QueueDir(), a.next.name)); err == nil {
				a.cur = &voice{src: a.next, name: a.next.name, label: Label(a.next.name), created: time.Now()}
			} else {
				a.next.close()
			}
			a.next = nil
		}
		return k > 0
	}
	if k < len(a.speech) && v.src.stalled(stallTimeout) {
		a.logf("%s stopped coming from its decoder for %s; going back to idle", v.label, stallTimeout)
		a.dropVoice()
	}
	return k > 0
}

// dropVoice stops the current sound and takes it out of the queue.
func (a *audioEngine) dropVoice() {
	a.cur.src.close()
	a.d.removeEntry(a.cur.name)
	a.endVoice()
}

func (a *audioEngine) endVoice() {
	v := a.cur
	a.cur = nil
	if v.caption != "" && a.d.Caption() == v.caption {
		a.d.SetCaption("")
	}
	a.st.set(func(s *Status) { s.NowPlaying = "" })
}

// fadeOut lowers b from step/total to (step-1)/total of full, smoothly.
func fadeOut(b []byte, step, total int) {
	n := len(b) / 4
	if n == 0 {
		return
	}
	g0 := float64(step) / float64(total)
	g1 := float64(step-1) / float64(total)
	for i := 0; i < n; i++ {
		g := g0 + (g1-g0)*float64(i)/float64(n)
		for c := 0; c < 2; c++ {
			o := i*4 + c*2
			v := float64(int16(binary.LittleEndian.Uint16(b[o:])))
			binary.LittleEndian.PutUint16(b[o:], uint16(int16(v*g)))
		}
	}
}

// checkBGM starts, changes or restarts the background music.
func (a *audioEngine) checkBGM() {
	stamp := ""
	if fi, err := os.Stat(a.d.BGMSettingsFile()); err == nil {
		stamp = fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
		if _, err := os.Stat(a.d.BGMFile()); err != nil {
			stamp = ""
		}
	}
	restart := stamp != a.bgmStamp
	if !restart && a.bgm != nil {
		if a.bgm.finished() {
			_, err := a.bgm.result()
			a.logf("the music %s stopped (%v); starting it again in 10 s", a.bgmSet.Name, err)
			a.bgm.close()
			a.bgm = nil
			a.bgmRetry = time.Now().Add(10 * time.Second)
		} else if a.bgm.stalled(3 * time.Second) {
			a.logf("the music %s stopped coming from its decoder; starting it again", a.bgmSet.Name)
			restart = true
		}
	}
	if !restart && (a.bgm != nil || stamp == "" || time.Now().Before(a.bgmRetry)) {
		return
	}
	if a.bgm != nil {
		a.bgm.close()
		a.bgm = nil
	}
	a.bgmStamp = stamp
	if stamp == "" {
		if a.bgmSet.Name != "" {
			a.logf("music off")
		}
		a.bgmSet = BGMSettings{}
		a.st.set(func(s *Status) { s.BGM = "" })
		return
	}
	set, err := a.d.ReadBGM()
	if err != nil {
		a.logf("reading the music settings: %v", err)
		return
	}
	if set.Name != a.bgmSet.Name || a.bgmGain == 0 {
		a.bgmGain = 0 // fade in
	}
	a.bgmSet = set
	a.bgm = startSource(a.ctx, a.bin, ffmpeg.LoopPCMArgs(a.d.BGMFile()), "bgm", bgmAhead)
	a.logf("music %s at %.0f%%, %.0f%% of that while talking", set.Name, set.Volume*100, set.Duck*100)
	label := set.Name
	a.st.set(func(s *Status) { s.BGM = label })
}

// mixBGM adds the music to out, at a volume that slides down while talking and back up after.
func (a *audioEngine) mixBGM(out []byte, talking bool) {
	if a.bgm == nil {
		return
	}
	clear(a.music)
	k, _ := a.bgm.take(a.music)
	target := a.bgmSet.Volume
	if talking {
		target *= a.bgmSet.Duck
	}
	g0 := a.bgmGain
	g1 := target
	if target < g0 {
		g1 = math.Max(target, g0-a.bgmSet.Volume/8) // down in about 160 ms
	} else if target > g0 {
		g1 = math.Min(target, g0+a.bgmSet.Volume/30) // back up in about 600 ms
	}
	a.bgmGain = g1
	n := k / 4
	for i := 0; i < n; i++ {
		g := g0 + (g1-g0)*float64(i)/float64(len(out)/4)
		for c := 0; c < 2; c++ {
			o := i*4 + c*2
			v := float64(int16(binary.LittleEndian.Uint16(out[o:]))) + g*float64(int16(binary.LittleEndian.Uint16(a.music[o:])))
			binary.LittleEndian.PutUint16(out[o:], uint16(clamp16(v)))
		}
	}
}

func clamp16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

// rmsDB is the loudness of s16le samples in dB below full scale; -100 for silence.
func rmsDB(b []byte) float64 {
	n := len(b) / 2
	if n == 0 {
		return -100
	}
	var sum float64
	for i := 0; i < n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(b[i*2:]))) / 32768
		sum += v * v
	}
	rms := math.Sqrt(sum / float64(n))
	if rms < 1e-5 {
		return -100
	}
	return 20 * math.Log10(rms)
}

// mouthMeter turns loudness into how open the mouth is: level 0 is closed, and each threshold reached opens it
// one step more. The thresholds are in dB against the sound's own loud parts, so a quiet voice and a loud one
// move the mouth alike. It opens at once and closes one step at a time, so it does not flutter.
type mouthMeter struct {
	thresholds []float64
	ref        float64
	level      int
	hold       int
}

// DefaultThresholds spreads levels-1 thresholds between 26 and 8 dB under a voice's loud parts.
func DefaultThresholds(levels int) []float64 {
	if levels < 2 {
		levels = 2
	}
	t := make([]float64, levels-1)
	for i := range t {
		if len(t) == 1 {
			t[i] = -26
		} else {
			t[i] = -26 + 18*float64(i)/float64(len(t)-1)
		}
	}
	return t
}

// calibrate sets the reference from the start of a sound: the loudness its loud 20 ms reach.
func (m *mouthMeter) calibrate(pcm []byte) {
	var dbs []float64
	for o := 0; o+chunk <= len(pcm); o += chunk {
		if v := rmsDB(pcm[o : o+chunk]); v > -60 {
			dbs = append(dbs, v)
		}
	}
	m.ref = -18
	if len(dbs) > 0 {
		sort.Float64s(dbs)
		m.ref = dbs[len(dbs)*9/10]
	}
	m.level, m.hold = 0, 0
}

func (m *mouthMeter) reset() { m.level, m.hold = 0, 0 }

func (m *mouthMeter) update(db float64) int {
	th := m.thresholds
	if len(th) == 0 {
		th = DefaultThresholds(3)
	}
	target := 0
	if db > -60 {
		for _, t := range th {
			if db-m.ref >= t {
				target++
			}
		}
	}
	switch {
	case target >= m.level:
		m.level, m.hold = target, 2
	case m.hold > 0:
		m.hold--
	default:
		m.level--
	}
	return m.level
}

// BGM files in the state directory.
func (d Dir) BGMFile() string         { return d.path("bgm") }
func (d Dir) BGMSettingsFile() string { return d.path("bgm.json") }

// SetBGM copies the music at src in and plays it with set.
func (d Dir) SetBGM(src string, set BGMSettings) error {
	if err := copyAtomic(src, d.BGMFile()); err != nil {
		return err
	}
	set.Name = filepath.Base(src)
	return d.WriteBGM(set)
}

// WriteBGM changes how the music plays.
func (d Dir) WriteBGM(set BGMSettings) error {
	b, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(d.BGMSettingsFile(), append(b, '\n'), 0o600)
}

// ReadBGM is how the music plays; os.ErrNotExist when there is none.
func (d Dir) ReadBGM() (BGMSettings, error) {
	var s BGMSettings
	b, err := os.ReadFile(d.BGMSettingsFile())
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if _, err := os.Stat(d.BGMFile()); err != nil {
		return s, err
	}
	return s, nil
}

// ClearBGM stops the music.
func (d Dir) ClearBGM() error {
	for _, f := range []string{d.BGMSettingsFile(), d.BGMFile()} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
