package live

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newDir(t *testing.T) Dir {
	t.Helper()
	d := Dir(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	return d
}

func srcFile(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func labels(t *testing.T, d Dir) []string {
	t.Helper()
	q, err := d.Queue()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range q {
		out = append(out, Label(n))
	}
	return out
}

func TestQueueOrdersByPriorityThenTime(t *testing.T) {
	d := newDir(t)
	// A name from before priorities counts as a comment.
	os.WriteFile(filepath.Join(d.QueueDir(), "0000000000000000001-old.wav"), []byte("x"), 0o600)
	for _, c := range []struct {
		name string
		p    Priority
	}{{"chat1.wav", PriorityChat}, {"comment1.wav", PriorityComment}, {"reply1.wav", PriorityReply}, {"chat2.wav", PriorityChat}, {"reply2.wav", PriorityReply}} {
		if _, err := d.EnqueueWith(srcFile(t, c.name), c.p, ""); err != nil {
			t.Fatal(err)
		}
	}
	got := strings.Join(labels(t, d), " ")
	want := "reply1.wav reply2.wav old.wav comment1.wav chat1.wav chat2.wav"
	if got != want {
		t.Fatalf("queue %q, want %q", got, want)
	}
	name, err := d.Say(srcFile(t, "urgent.wav"), PriorityChat, true, "hey")
	if err != nil {
		t.Fatal(err)
	}
	if PriorityOf(name) != PriorityNow || labels(t, d)[0] != "urgent.wav" {
		t.Fatalf("an interruption should go first: %v", labels(t, d))
	}
	if c, ok := d.QueueCaption(name); !ok || c != "hey" {
		t.Fatalf("caption %q %v", c, ok)
	}
	req, keep := d.takeSkip()
	if !req || keep != name {
		t.Fatalf("takeSkip = %v %q, want the interruption kept", req, keep)
	}
	if req, _ := d.takeSkip(); req {
		t.Fatal("a skip request is taken once")
	}
	if n, _ := d.Idle(); n != 7 {
		t.Fatalf("idle removed %d, want 7", n)
	}
	if _, err := os.Stat(d.captionSidecar(name)); err == nil {
		t.Fatal("idle should remove captions too")
	}
	if req, keep := d.takeSkip(); !req || keep != "" {
		t.Fatal("idle should stop the sound playing")
	}
}

func TestParsePriority(t *testing.T) {
	for in, want := range map[string]Priority{"": PriorityComment, "reply": PriorityReply, "CHAT": PriorityChat, "comment": PriorityComment} {
		if p, err := ParsePriority(in); err != nil || p != want {
			t.Errorf("ParsePriority(%q) = %v, %v", in, p, err)
		}
	}
	if _, err := ParsePriority("urgent"); err == nil {
		t.Error("an unknown priority should be refused")
	}
}

// tone is 20 ms of a sine at amplitude a (0..1).
func tone(a float64) []byte {
	b := make([]byte, chunk)
	for i := 0; i < chunk/4; i++ {
		v := int16(a * 32767 * math.Sin(2*math.Pi*300*float64(i)/48000))
		binary.LittleEndian.PutUint16(b[i*4:], uint16(v))
		binary.LittleEndian.PutUint16(b[i*4+2:], uint16(v))
	}
	return b
}

func TestMouthFollowsLoudness(t *testing.T) {
	var m mouthMeter
	m.thresholds = DefaultThresholds(3) // -26 and -8 under the loud parts
	var calib []byte
	for i := 0; i < 20; i++ {
		calib = append(calib, tone(0.5)...)
	}
	m.calibrate(calib)
	if math.Abs(m.ref-rmsDB(tone(0.5))) > 0.1 {
		t.Fatalf("reference %.1f dB, want the loud parts' %.1f", m.ref, rmsDB(tone(0.5)))
	}
	if l := m.update(rmsDB(tone(0.5))); l != 2 {
		t.Fatalf("loud: level %d, want 2 (open)", l)
	}
	if l := m.update(rmsDB(tone(0.5 / 8))); l != 2 {
		t.Fatalf("it should hold for a moment before closing, got %d", l)
	}
	m.update(rmsDB(tone(0.5 / 8)))
	if l := m.update(rmsDB(tone(0.5 / 8))); l != 1 {
		t.Fatalf("then close one step at a time: got %d, want 1", l)
	}
	if l := m.update(rmsDB(tone(0.5 / 8))); l != 1 {
		t.Fatalf("a quiet part keeps it half open: got %d", l)
	}
	for i := 0; i < 4; i++ {
		m.update(-100)
	}
	if m.level != 0 {
		t.Fatalf("silence should close the mouth, level %d", m.level)
	}
}

func TestFadeOutGoesDown(t *testing.T) {
	b := tone(1)
	before := rmsDB(b)
	fadeOut(b, 1, 3) // the last third: from 1/3 down to nothing
	if after := rmsDB(b); after > before-12 {
		t.Fatalf("faded %.1f dB to %.1f dB", before, after)
	}
	end := b[len(b)-40:]
	if rmsDB(end) > -40 {
		t.Fatal("the fade should end in silence")
	}
}

// frameWith is a w by h yuv420p frame of bg with a box of colour c.
func frameWith(w, h int, bg, c yuv, box rect) []byte {
	f := make([]byte, w*h*3/2)
	fill(f, w, h, bg)
	b := make([]byte, box.w*box.h*3/2)
	fill(b, box.w, box.h, c)
	place(f, w, h, b, box)
	return f
}

func TestHeadTopAndAlignment(t *testing.T) {
	w, h := 320, 180
	green := yuv{120, 60, 60}
	white := yuv{235, 128, 128}
	idle := &clip{frames: [][]byte{frameWith(w, h, green, white, rect{140, 40, 40, 60})}, bg: green}
	talk := &clip{frames: [][]byte{frameWith(w, h, green, white, rect{160, 60, 40, 60})}, bg: green}
	if bg, flat := cornerColour(idle.frames[0], w, h); !flat || colourDistance(bg, green) > 1 {
		t.Fatalf("background %v flat %v", bg, flat)
	}
	idle.measure(w, h)
	talk.measure(w, h)
	if !idle.anchored || abs(idle.anchorX-159) > 2 || idle.anchorY != 40 {
		t.Fatalf("idle head at (%d, %d) %v, want about (160, 40)", idle.anchorX, idle.anchorY, idle.anchored)
	}
	talk.shift(even(idle.anchorX-talk.anchorX), even(idle.anchorY-talk.anchorY), w, h)
	talk.measure(w, h)
	if talk.anchorX != idle.anchorX || talk.anchorY != idle.anchorY {
		t.Fatalf("after aligning, talk's head is at (%d, %d), idle's at (%d, %d)", talk.anchorX, talk.anchorY, idle.anchorX, idle.anchorY)
	}
	// What the move uncovered is background, not black.
	if got := talk.frames[0][(h-1)*w+(w-1)]; got != byte(green[0]) {
		t.Fatalf("uncovered corner Y %d, want the background's %v", got, green[0])
	}
}

func TestBlendUsesAlpha(t *testing.T) {
	w, h := 16, 16
	f := make([]byte, w*h*3/2)
	fill(f, w, h, yuv{100, 128, 128})
	p := &patch{x: 4, y: 4, w: 4, h: 4, y_: make([]byte, 16), u: make([]byte, 4), v: make([]byte, 4), a: make([]byte, 16)}
	for i := range p.y_ {
		p.y_[i] = 200
	}
	for i := range p.u {
		p.u[i], p.v[i] = 50, 200
	}
	for i := range p.a {
		p.a[i] = 255
	}
	p.a[0] = 0 // one clear pixel
	blend(f, w, h, p)
	if f[4*w+4] != 100 {
		t.Fatalf("a clear pixel changed: %d", f[4*w+4])
	}
	if f[5*w+5] != 200 {
		t.Fatalf("an opaque pixel: %d, want 200", f[5*w+5])
	}
	if f[0] != 100 {
		t.Fatal("outside the patch changed")
	}
}

func TestControlHTTP(t *testing.T) {
	d := newDir(t)
	tools := &controlTools{}
	srv := httptest.NewServer(controlHandler(d, tools))
	defer srv.Close()
	do := func(method, path, ct, body, host string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if host != "" {
			req.Host = host
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return resp.StatusCode, sb.String()
	}
	if code, _ := do("POST", "/caption", "application/json", `{"text":"hi"}`, "evil.example:80"); code != http.StatusForbidden {
		t.Fatalf("a request for another host name got %d, want 403", code)
	}
	if code, _ := do("POST", "/caption", "text/plain", `{"text":"hi"}`, ""); code != http.StatusUnsupportedMediaType {
		t.Fatalf("a text/plain body (which a web page can send) got %d, want 415", code)
	}
	if code, _ := do("GET", "/idle", "", "", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /idle got %d", code)
	}
	if code, body := do("POST", "/caption", "application/json", `{"text":"hello there"}`, ""); code != 200 || d.Caption() != "hello there" {
		t.Fatalf("caption: %d %s, now %q", code, body, d.Caption())
	}
	if code, _ := do("POST", "/say", "application/json", `{"file":"/x.wav"}`, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("say before the stream is ready got %d, want 503", code)
	}
	d.EnqueueWith(srcFile(t, "a.wav"), PriorityChat, "")
	if code, body := do("POST", "/idle", "application/json", `{}`, ""); code != 200 || !strings.Contains(body, `"removed":1`) {
		t.Fatalf("idle: %d %s", code, body)
	}
	if code, body := do("POST", "/bgm", "application/json", `{"volume":2}`, ""); code != 400 || !strings.Contains(body, "0 to 1") {
		t.Fatalf("bgm volume 2: %d %s", code, body)
	}
	for _, addr := range []string{"127.0.0.1:8787", "localhost:1", "[::1]:9"} {
		if err := CheckLoopback(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:8787", ":8787", "192.168.1.2:80", "example.com:80"} {
		if err := CheckLoopback(addr); err == nil {
			t.Errorf("%s should be refused", addr)
		}
	}
}

func TestInboxQueuesByFolder(t *testing.T) {
	d := newDir(t)
	inbox := d.path("inbox")
	var mu sync.Mutex
	var logs []string
	logf := func(f string, a ...any) {
		mu.Lock()
		logs = append(logs, f)
		mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchInbox(ctx, d, inbox, logf)
	os.WriteFile(filepath.Join(inbox, "chat", "small.wav"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(inbox, "reply", "answer.txt"), []byte("the answer"), 0o600)
	os.WriteFile(filepath.Join(inbox, "reply", "answer.wav"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(inbox, "reply", ".writing.wav"), []byte("x"), 0o600)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(labels(t, d)) < 2 {
		time.Sleep(50 * time.Millisecond)
	}
	q, _ := d.Queue()
	if got := strings.Join(labels(t, d), " "); got != "answer.wav small.wav" {
		t.Fatalf("queue %q, want the reply first", got)
	}
	if c, ok := d.QueueCaption(q[0]); !ok || c != "the answer" {
		t.Fatalf("caption %q %v", c, ok)
	}
	if _, err := os.Stat(filepath.Join(inbox, "reply", ".writing.wav")); err != nil {
		t.Fatal("a file still being written (a dot name) should be left alone")
	}
	os.WriteFile(filepath.Join(inbox, "idle"), nil, 0o600)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(labels(t, d)) > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if len(labels(t, d)) != 0 {
		t.Fatal("inbox/idle should empty the queue")
	}
}

func needFFmpeg(t *testing.T) string {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	return bin
}

func TestAudioEnginePlaysByPriorityAndTalks(t *testing.T) {
	bin := needFFmpeg(t)
	d := newDir(t)
	dir := t.TempDir()
	mk := func(name, expr string) string {
		p := filepath.Join(dir, name)
		out, err := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", expr, p).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return p
	}
	chatty := mk("chat.wav", "aevalsrc='0.5*sin(2*PI*300*t)*(0.5+0.5*sin(2*PI*3*t))':d=0.6:s=48000")
	reply := mk("reply.wav", "aevalsrc='0.5*sin(2*PI*300*t)':d=0.4:s=48000")
	d.EnqueueWith(chatty, PriorityChat, "chat caption")
	d.EnqueueWith(reply, PriorityReply, "")

	var mu sync.Mutex
	var logs []string
	logf := func(f string, a ...any) {
		mu.Lock()
		logs = append(logs, strings.TrimSpace(fmt.Sprintf(f, a...)))
		mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &keeper{d: d}
	sg := newStage(16, 16)
	a := newAudioEngine(ctx, d, bin, st, sg, logf)
	defer a.close()
	out := make([]byte, chunk)
	sawTalking, sawOpen, sawCaption := false, false, false
	gaps := 0
	for n := int64(0); n < 300; n++ {
		a.step(n, out)
		if sg.talking.Load() {
			sawTalking = true
		}
		if sg.mouth.Load() > 0 {
			sawOpen = true
		}
		if d.Caption() == "chat caption" {
			sawCaption = true
		}
		if a.cur != nil && a.cur.playing && rmsDB(out) < -60 {
			gaps++
		}
		time.Sleep(2 * time.Millisecond)
		if n > 20 && a.cur == nil && a.hold == 0 && len(labels(t, d)) == 0 {
			break
		}
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	i, j := strings.Index(joined, "playing reply.wav"), strings.Index(joined, "playing chat.wav")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("the reply should play before the chat:\n%s", joined)
	}
	if !sawTalking || !sawOpen {
		t.Fatalf("talking %v, mouth opened %v", sawTalking, sawOpen)
	}
	if !sawCaption || d.Caption() != "" {
		t.Fatalf("the caption should show while its sound plays and go after (saw %v, now %q)", sawCaption, d.Caption())
	}
	if a.mode != "idle" || sg.talking.Load() {
		t.Fatal("back to idle after the queue empties")
	}
	if gaps > 3 {
		t.Fatalf("%d silent chunks while playing: the next sound was not ready", gaps)
	}
}

func TestLoadAvatarChecksAndAligns(t *testing.T) {
	bin := needFFmpeg(t)
	dir := t.TempDir()
	run := func(args ...string) {
		out, err := exec.Command(bin, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	run("-f", "lavfi", "-i", "color=c=0x00b140:s=320x180:d=0.5:r=10", "-vf", "drawbox=x=140:y=40:w=40:h=60:color=white:t=fill", "-pix_fmt", "yuv420p", filepath.Join(dir, "idle.mp4"))
	run("-f", "lavfi", "-i", "color=c=0x00b140:s=320x180:d=0.5:r=10", "-vf", "drawbox=x=150:y=50:w=40:h=60:color=white:t=fill", "-pix_fmt", "yuv420p", filepath.Join(dir, "talk.mp4"))
	for i := 0; i < 2; i++ {
		run("-f", "lavfi", "-i", "color=c=red:s=20x10,format=rgba", "-vf", "geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='if(lt(Y,5),255,0)'",
			"-frames:v", "1", filepath.Join(dir, "m"+string(rune('0'+i))+".png"))
	}
	os.WriteFile(filepath.Join(dir, AvatarFile), []byte(`{"idle":"idle.mp4","talk":"talk.mp4","mouth":{"x":150,"y":80,"frames":["m0.png","m1.png"]}}`), 0o600)
	a, err := LoadAvatar(context.Background(), bin, dir, 640, 360, 10)
	if err != nil {
		t.Fatal(err)
	}
	var text []string
	for _, f := range a.Findings {
		text = append(text, f.Level+" "+f.Text)
	}
	report := strings.Join(text, "\n")
	if p := a.Problems(); len(p) > 0 {
		t.Fatalf("problems:\n%s", report)
	}
	if !strings.Contains(report, "moved talk by (-20, -20)") {
		t.Fatalf("talk should be moved onto idle's head:\n%s", report)
	}
	if len(a.Idle.frames) != 5 || len(a.Mouth) != 2 || a.Mouth[0].x != 300 || a.Mouth[0].y != 160 || a.Mouth[0].w != 40 {
		t.Fatalf("frames %d, mouth %d at (%d,%d) %dx%d", len(a.Idle.frames), len(a.Mouth), a.Mouth[0].x, a.Mouth[0].y, a.Mouth[0].w, a.Mouth[0].h)
	}

	// The stage shows idle, then talk with the mouth.
	sg := newStage(640, 360)
	sg.avatar.Store(a)
	if f := sg.frame(); &f[0] != &a.Idle.frames[0][0] {
		t.Fatal("not talking: idle's first frame")
	}
	sg.talking.Store(true)
	sg.mouth.Store(1)
	f := sg.frame()
	if y := f[161*640+310]; y > 120 {
		t.Fatalf("the open mouth (red) should be pasted: Y %d", y)
	}

	os.WriteFile(filepath.Join(dir, AvatarFile), []byte(`{"idle":"missing.mp4","mouth":{"x":0,"y":0,"frames":["m0.png"]}}`), 0o600)
	if _, err := LoadAvatar(context.Background(), bin, dir, 640, 360, 10); err == nil || !strings.Contains(err.Error(), "at least two") {
		t.Fatalf("one mouth frame should be refused: %v", err)
	}
	os.WriteFile(filepath.Join(dir, AvatarFile), []byte(`{"idle":"missing.mp4"}`), 0o600)
	a, err = LoadAvatar(context.Background(), bin, dir, 640, 360, 10)
	if err != nil || len(a.Problems()) == 0 {
		t.Fatalf("a missing clip should be a problem: %v", err)
	}
}
