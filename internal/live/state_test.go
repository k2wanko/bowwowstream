package live

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQueueKeepsOrderAndNames(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	for _, n := range []string{"b talk.wav", "a.wav", "c.wav"} {
		p := filepath.Join(src, n)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Enqueue(p); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(d.QueueDir(), ".partial"), nil, 0o600)
	q, err := d.Queue()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range q {
		got = append(got, Label(n))
	}
	want := []string{"b talk.wav", "a.wav", "c.wav"}
	if len(got) != len(want) {
		t.Fatalf("queue %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("queue %v, want %v (in the order added)", got, want)
		}
	}
	n, err := d.ClearQueue()
	if err != nil || n != 3 {
		t.Fatalf("ClearQueue = %d, %v", n, err)
	}
	if q, _ := d.Queue(); len(q) != 0 {
		t.Fatalf("queue after clear: %v", q)
	}
	if _, err := os.Stat(d.SkipFile()); err != nil {
		t.Fatal("clearing the queue should also skip the sound playing")
	}
}

func TestConfigAndCaptionSurvive(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(string(d)); fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode %v, want 0700", fi.Mode().Perm())
	}
	c := Config{URL: "rtmp://a.example/live2", Preset: "low", Enabled: true}
	if err := d.WriteConfig(c); err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadConfig()
	if err != nil || got.URL != c.URL || !got.Enabled || got.Preset != "low" {
		t.Fatalf("ReadConfig = %+v, %v", got, err)
	}
	if err := d.SetCaption("こんにちは"); err != nil {
		t.Fatal(err)
	}
	if d.Caption() != "こんにちは" {
		t.Fatalf("caption %q", d.Caption())
	}
}

func TestRunningFollowsTheLock(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Running(); ok {
		t.Fatal("running before anyone took the lock")
	}
	f, err := d.lock()
	if err != nil {
		t.Fatal(err)
	}
	if pid, ok := d.Running(); !ok || pid != os.Getpid() {
		t.Fatalf("Running = %d, %v", pid, ok)
	}
	if _, err := d.lock(); err == nil {
		t.Fatal("a second daemon took the lock")
	}
	f.Close()
	if _, ok := d.Running(); ok {
		t.Fatal("still running after the lock was let go")
	}
}

func TestKeyWorked(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.Ensure(); err != nil {
		t.Fatal(err)
	}
	if d.KeyWorked("abcd-1234") {
		t.Fatal("a key worked before it was ever used")
	}
	if err := d.SetKeyWorked("abcd-1234"); err != nil {
		t.Fatal(err)
	}
	if !d.KeyWorked("abcd-1234") || d.KeyWorked("other-key") {
		t.Fatal("KeyWorked does not follow the key")
	}
	b, _ := os.ReadFile(d.KeyOKFile())
	if strings.Contains(string(b), "abcd") {
		t.Fatal("the key itself was written down")
	}
}

func TestReconnectEvery(t *testing.T) {
	for in, want := range map[string]time.Duration{"": DefaultReconnect, "0": 0, "90m": 90 * time.Minute} {
		if got, err := (Config{Reconnect: in}).ReconnectEvery(); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"10s", "-5m", "soon"} {
		if _, err := (Config{Reconnect: bad}).ReconnectEvery(); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
