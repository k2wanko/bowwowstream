// Package live keeps one stream going in the background: a daemon that encodes the current picture and a queue of
// sounds with one ffmpeg, and a directory of plain files through which commands change what it plays. Everything
// lives under the user's home, so that a new VM with the same home (as Muse gives) can pick the stream up again.
package live

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config is what "bowwowstream start" was told; the daemon reads it every time it starts.
type Config struct {
	URL        string `json:"url"`      // rtmp[s]://host[:port]/app, without the key
	KeyFile    string `json:"key_file"` // absolute path of the file that holds the key
	Preset     string `json:"preset,omitempty"`
	Size       string `json:"size,omitempty"`
	FPS        int    `json:"fps,omitempty"`
	VideoKbps  int    `json:"video_kbps,omitempty"`
	AudioKbps  int    `json:"audio_kbps,omitempty"`
	X264Preset string `json:"x264_preset,omitempty"`
	Threads    int    `json:"threads,omitempty"`
	FFmpeg     string `json:"ffmpeg,omitempty"`
	Transport  string `json:"transport,omitempty"`
	Proxy      string `json:"proxy,omitempty"`
	CAFile     string `json:"ca_file,omitempty"`
	Font       string `json:"font,omitempty"`
	// Reconnect is how long one connection may stay up before the daemon opens a new one, as a Go duration
	// ("110m"); "" means DefaultReconnect and "0" never.
	Reconnect string `json:"reconnect_every,omitempty"`
	// Enabled is whether the stream should be running; "resume" starts the daemon only when it is.
	Enabled bool `json:"enabled"`
	// Disabled says why the daemon turned Enabled off by itself, such as a key the server refused.
	Disabled string `json:"disabled,omitempty"`
}

// DefaultReconnect is a little under the two hours after which Muse's network drops a connection.
const DefaultReconnect = 110 * time.Minute

// ReconnectEvery is c.Reconnect as a duration.
func (c Config) ReconnectEvery() (time.Duration, error) {
	switch c.Reconnect {
	case "":
		return DefaultReconnect, nil
	case "0":
		return 0, nil
	}
	d, err := time.ParseDuration(c.Reconnect)
	if err != nil || d < 0 || d > 0 && d < time.Minute {
		return 0, fmt.Errorf("--reconnect-every %q: give a duration of a minute or more, such as 110m, or 0 for never", c.Reconnect)
	}
	return d, nil
}

// Status is what the daemon last reported.
type Status struct {
	PID        int       `json:"pid"`
	State      string    `json:"state"` // starting, connecting, streaming, reconnecting, waiting, stopped, failed
	Since      time.Time `json:"since"`
	Updated    time.Time `json:"updated"`
	Server     string    `json:"server"`
	Route      string    `json:"route,omitempty"`
	Kbps       float64   `json:"kbps"`
	Speed      float64   `json:"speed"`
	Image      string    `json:"image"`
	Caption    string    `json:"caption"`
	Captions   bool      `json:"captions"` // whether captions can be drawn
	NowPlaying string    `json:"now_playing"`
	Queue      []string  `json:"queue"`
	LastError  string    `json:"last_error,omitempty"`
}

// Dir is the directory that holds a stream's files.
type Dir string

// DefaultDir is $BOWWOW_HOME, else $XDG_STATE_HOME/bowwowstream, else ~/.local/state/bowwowstream.
func DefaultDir() (Dir, error) {
	if d := os.Getenv("BOWWOW_HOME"); d != "" {
		return Dir(d), nil
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return Dir(filepath.Join(d, "bowwowstream")), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return Dir(filepath.Join(home, ".local", "state", "bowwowstream")), nil
}

func (d Dir) path(name string) string { return filepath.Join(string(d), name) }

// The files in a Dir.
func (d Dir) ConfigFile() string  { return d.path("config.json") }
func (d Dir) StatusFile() string  { return d.path("status.json") }
func (d Dir) ImageFile() string   { return d.path("image") }
func (d Dir) ImageName() string   { return d.path("image.name") }
func (d Dir) CaptionFile() string { return d.path("caption.txt") }
func (d Dir) QueueDir() string    { return d.path("queue") }
func (d Dir) SkipFile() string    { return d.path("skip") }
func (d Dir) LockFile() string    { return d.path("daemon.lock") }
func (d Dir) LogFile() string     { return d.path("daemon.log") }
func (d Dir) KeyOKFile() string   { return d.path("key-ok") }

// Ensure makes the directory and its queue, readable only by the user.
func (d Dir) Ensure() error {
	if err := os.MkdirAll(d.QueueDir(), 0o700); err != nil {
		return err
	}
	return os.Chmod(string(d), 0o700)
}

// ReadConfig returns the saved configuration; os.ErrNotExist when there is none.
func (d Dir) ReadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(d.ConfigFile())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", d.ConfigFile(), err)
	}
	return c, nil
}

// WriteConfig saves c.
func (d Dir) WriteConfig(c Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(d.ConfigFile(), append(b, '\n'), 0o600)
}

// ReadStatus returns what the daemon last wrote.
func (d Dir) ReadStatus() (Status, error) {
	var s Status
	b, err := os.ReadFile(d.StatusFile())
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func (d Dir) writeStatus(s Status) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(d.StatusFile(), append(b, '\n'), 0o600)
}

// SetImage copies the picture at src in as the one to show.
func (d Dir) SetImage(src string) error {
	if err := copyAtomic(src, d.ImageFile()); err != nil {
		return err
	}
	return writeAtomic(d.ImageName(), []byte(filepath.Base(src)+"\n"), 0o600)
}

// ClearImage goes back to a black picture.
func (d Dir) ClearImage() error {
	for _, f := range []string{d.ImageFile(), d.ImageName()} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ImageLabel is the name of the picture shown, or "" for black.
func (d Dir) ImageLabel() string {
	if _, err := os.Stat(d.ImageFile()); err != nil {
		return ""
	}
	b, _ := os.ReadFile(d.ImageName())
	if s := strings.TrimSpace(string(b)); s != "" {
		return s
	}
	return "image"
}

// SetCaption replaces the caption; "" removes it.
func (d Dir) SetCaption(text string) error {
	// ffmpeg reads the file again for every frame, so it is replaced in one step.
	return writeAtomic(d.CaptionFile(), []byte(strings.TrimRight(text, "\n")), 0o600)
}

// Caption is the caption drawn now.
func (d Dir) Caption() string {
	b, _ := os.ReadFile(d.CaptionFile())
	return string(b)
}

// Enqueue copies the sound at src to the end of the queue and returns its name there.
func (d Dir) Enqueue(src string) (string, error) {
	name := fmt.Sprintf("%019d-%s", time.Now().UnixNano(), sanitize(filepath.Base(src)))
	return name, copyAtomic(src, filepath.Join(d.QueueDir(), name))
}

// Queue lists the sounds waiting, the one playing first.
func (d Dir) Queue() ([]string, error) {
	ents, err := os.ReadDir(d.QueueDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// ClearQueue removes every sound waiting, and the one playing.
func (d Dir) ClearQueue() (int, error) {
	names, err := d.Queue()
	for _, n := range names {
		os.Remove(filepath.Join(d.QueueDir(), n))
	}
	if len(names) > 0 {
		_ = d.Skip() // the one playing is still open in the decoder
	}
	return len(names), err
}

// keyID names a key without revealing it.
func keyID(key string) string {
	h := sha256.Sum256([]byte("bowwowstream key\x00" + key))
	return hex.EncodeToString(h[:8])
}

// KeyWorked reports whether the server once took a stream with this key.
func (d Dir) KeyWorked(key string) bool {
	b, err := os.ReadFile(d.KeyOKFile())
	return err == nil && strings.TrimSpace(string(b)) == keyID(key)
}

// SetKeyWorked records that the server took a stream with this key.
func (d Dir) SetKeyWorked(key string) error {
	if d.KeyWorked(key) {
		return nil
	}
	return writeAtomic(d.KeyOKFile(), []byte(keyID(key)+"\n"), 0o600)
}

// Skip asks the daemon to stop the sound playing now.
func (d Dir) Skip() error { return os.WriteFile(d.SkipFile(), nil, 0o600) }

// Label is a queue entry's name as the user gave it.
func Label(name string) string {
	if i := strings.IndexByte(name, '-'); i == 19 {
		return name[i+1:]
	}
	return name
}

// Running returns the daemon's process id when one holds the lock.
func (d Dir) Running() (int, bool) {
	f, err := os.OpenFile(d.LockFile(), os.O_RDWR, 0)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return 0, false
	}
	b, _ := io.ReadAll(f)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid, true
}

// lock takes the daemon's lock for this process; it is held until the process ends.
func (d Dir) lock() (*os.File, error) {
	f, err := os.OpenFile(d.LockFile(), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("another bowwowstream daemon is running")
	}
	f.Truncate(0)
	f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	return f, nil
}

func sanitize(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r == 0 || r < ' ' {
			return '_'
		}
		return r
	}, s)
	if s == "" || strings.HasPrefix(s, ".") {
		s = "_" + s
	}
	return s
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), mode)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func copyAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil {
		return err
	} else if fi.IsDir() {
		return fmt.Errorf("%s is a directory", src)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-")
	if err != nil {
		return err
	}
	_, err = io.Copy(tmp, in)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
