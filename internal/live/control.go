package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/k2wanko/bowwowstream/internal/ffmpeg"
)

// CheckSound decodes all of file, so that one ffmpeg cannot play, or that breaks part way, is refused before it
// is queued, and returns how long it plays.
func CheckSound(ctx context.Context, bin, file string) (time.Duration, error) {
	fi, err := os.Stat(file)
	if err != nil {
		return 0, err
	}
	if fi.IsDir() {
		return 0, fmt.Errorf("%s is a folder", file)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, ffmpeg.PCMArgs(file)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	n, _ := io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		return 0, errors.New(firstNonEmpty(strings.TrimSpace(stderr.String()), err.Error()))
	}
	if n == 0 {
		return 0, errNoSound
	}
	return time.Duration(n) * time.Second / time.Duration(ffmpeg.PCMRate*ffmpeg.PCMChannels*2), nil
}

// The inbox is a folder that other programs drop files into, for those that can only write files:
//
//	inbox/now/      a sound here interrupts what is playing and plays at once
//	inbox/reply/    a reply in a conversation
//	inbox/comment/  a reply to a comment (also sounds put in inbox/ itself)
//	inbox/chat/     small talk
//	NAME.txt        next to NAME.wav: the caption drawn while it plays (write it before the sound)
//	inbox/idle      any file by this name: stop talking and empty the queue
//	inbox/skip      stop the sound playing now
//	inbox/caption.txt  the caption to draw
//
// A file is taken once its size has stayed the same for a moment; names starting with "." are left alone, so a
// program can write ".line.wav" and rename it when it is complete.
var inboxDirs = []struct {
	name string
	p    Priority
}{{"now", PriorityNow}, {"reply", PriorityReply}, {"comment", PriorityComment}, {"chat", PriorityChat}, {"", PriorityComment}}

// EnsureInbox makes the inbox folder and its priority folders.
func EnsureInbox(dir string) error {
	for _, s := range inboxDirs {
		if err := os.MkdirAll(filepath.Join(dir, s.name), 0o700); err != nil {
			return err
		}
	}
	return nil
}

func partial(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "~") {
		return true
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".tmp", ".part", ".partial", ".crdownload", ".swp":
		return true
	}
	return false
}

// watchInbox moves what arrives in the inbox into the queue.
func watchInbox(ctx context.Context, d Dir, dir string, logf func(string, ...any)) {
	if err := EnsureInbox(dir); err != nil {
		logf("could not make the inbox %s: %v", dir, err)
		return
	}
	seen := map[string]string{}
	for {
		next := map[string]string{}
		for _, sub := range inboxDirs {
			folder := filepath.Join(dir, sub.name)
			ents, err := os.ReadDir(folder)
			if err != nil {
				continue
			}
			for _, e := range ents {
				name := e.Name()
				if e.IsDir() || partial(name) {
					continue
				}
				path := filepath.Join(folder, name)
				fi, err := e.Info()
				if err != nil {
					continue
				}
				if strings.EqualFold(filepath.Ext(name), ".txt") && !(sub.name == "" && name == "caption.txt") {
					if time.Since(fi.ModTime()) > 10*time.Minute {
						os.Remove(path) // a caption whose sound never came
					}
					continue
				}
				key := fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
				next[path] = key
				if seen[path] != key {
					continue // still being written, or just arrived: take it on the next look
				}
				delete(next, path)
				d.takeInbox(sub.name, sub.p, folder, name, logf)
			}
		}
		seen = next
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (d Dir) takeInbox(sub string, p Priority, folder, name string, logf func(string, ...any)) {
	path := filepath.Join(folder, name)
	if sub == "" {
		switch name {
		case "idle":
			os.Remove(path)
			n, _ := d.Idle()
			logf("inbox: idle (removed %d from the queue)", n)
			return
		case "skip":
			os.Remove(path)
			d.Skip()
			logf("inbox: skip")
			return
		case "caption.txt":
			b, err := os.ReadFile(path)
			os.Remove(path)
			if err == nil {
				d.SetCaption(string(b))
				logf("inbox: caption %q", strings.TrimSpace(string(b)))
			}
			return
		}
	}
	caption := ""
	capFile := filepath.Join(folder, strings.TrimSuffix(name, filepath.Ext(name))+".txt")
	if b, err := os.ReadFile(capFile); err == nil {
		caption = strings.TrimSpace(string(b))
		os.Remove(capFile)
	}
	qn, err := d.adoptWith(path, name, p, caption)
	if err != nil {
		logf("inbox: could not take %s: %v", name, err)
		os.Remove(path)
		return
	}
	logf("inbox: queued %s (%s)", Label(qn), p)
	if p == PriorityNow {
		d.interrupt(qn)
	}
}

// adoptWith moves src into the queue, with its caption.
func (d Dir) adoptWith(src, label string, p Priority, caption string) (string, error) {
	name := queueName(p, label)
	if caption != "" {
		if err := writeAtomic(d.captionSidecar(name), []byte(caption), 0o600); err != nil {
			return "", err
		}
	}
	dst := filepath.Join(d.QueueDir(), name)
	if err := os.Rename(src, dst); err != nil {
		if err := copyAtomic(src, dst); err != nil {
			os.Remove(d.captionSidecar(name))
			return "", err
		}
		os.Remove(src)
	}
	return name, nil
}

// controlTools is what the HTTP interface needs from the running stream.
type controlTools struct {
	bin  atomic.Pointer[string]
	size atomic.Pointer[[2]int]
}

// CheckLoopback refuses an address other programs on the network could reach: the interface has no password,
// so it listens only on this machine.
func CheckLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--http %q: give host:port, such as 127.0.0.1:8787", addr)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--http %q: the control interface has no password, so it listens only on 127.0.0.1 or ::1", addr)
	}
	return nil
}

// serveControl runs the HTTP interface until ctx ends.
func serveControl(ctx context.Context, d Dir, addr string, tools *controlTools, logf func(string, ...any)) (string, error) {
	if err := CheckLoopback(addr); err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: controlHandler(d, tools), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("the control interface stopped: %v", err)
		}
	}()
	return ln.Addr().String(), nil
}

type httpError struct {
	code int
	msg  string
}

func (e httpError) Error() string { return e.msg }

func controlHandler(d Dir, tools *controlTools) http.Handler {
	mux := http.NewServeMux()
	handle := func(path, method string, f func(r *http.Request) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			// Only programs on this machine, by its own name: a web page that a browser here opens cannot make
			// these requests (its Host would be another name, and JSON or sound bodies need a CORS preflight
			// this server never answers).
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			host = strings.Trim(host, "[]")
			if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "only for programs on this machine"})
				return
			}
			if r.Method != method {
				w.Header().Set("Allow", method)
				writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "use " + method})
				return
			}
			out, err := f(r)
			if err != nil {
				code := http.StatusBadRequest
				var he httpError
				if errors.As(err, &he) {
					code = he.code
				}
				writeJSON(w, code, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
		})
	}
	readJSON := func(r *http.Request, v any) error {
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			return httpError{http.StatusUnsupportedMediaType, "send JSON with Content-Type: application/json"}
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			return fmt.Errorf("reading the JSON: %v", err)
		}
		return nil
	}
	bin := func() (string, error) {
		b := tools.bin.Load()
		if b == nil {
			return "", httpError{http.StatusServiceUnavailable, "the stream is starting; try again in a moment"}
		}
		return *b, nil
	}

	handle("/status", http.MethodGet, func(r *http.Request) (any, error) {
		s, err := d.ReadStatus()
		if err != nil {
			return nil, err
		}
		return s, nil
	})
	handle("/say", http.MethodPost, func(r *http.Request) (any, error) {
		var req struct {
			File      string `json:"file"`
			Priority  string `json:"priority"`
			Interrupt bool   `json:"interrupt"`
			Caption   string `json:"caption"`
		}
		ct := r.Header.Get("Content-Type")
		upload, label := "", ""
		if strings.HasPrefix(ct, "application/json") {
			if err := readJSON(r, &req); err != nil {
				return nil, err
			}
			if req.File == "" {
				return nil, errors.New(`give "file", the path of a sound on this machine`)
			}
		} else if strings.HasPrefix(ct, "audio/") || ct == "application/octet-stream" {
			q := r.URL.Query()
			req.Priority, req.Caption = q.Get("priority"), q.Get("caption")
			req.Interrupt, _ = strconv.ParseBool(q.Get("interrupt"))
			label = filepath.Base(q.Get("name"))
			if q.Get("name") == "" {
				label = "upload"
			}
			f, err := os.CreateTemp(string(d), ".upload-")
			if err != nil {
				return nil, err
			}
			defer os.Remove(f.Name())
			_, err = io.Copy(f, io.LimitReader(r.Body, 512<<20))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return nil, err
			}
			upload = f.Name()
			req.File = upload
		} else {
			return nil, httpError{http.StatusUnsupportedMediaType, "send JSON {\"file\": ...}, or the sound itself as audio/* or application/octet-stream"}
		}
		p, err := ParsePriority(req.Priority)
		if err != nil {
			return nil, err
		}
		b, err := bin()
		if err != nil {
			return nil, err
		}
		dur, err := CheckSound(r.Context(), b, req.File)
		if err != nil {
			return nil, fmt.Errorf("cannot play %s: %v", filepath.Base(req.File), err)
		}
		var name string
		if upload != "" {
			if req.Interrupt {
				p = PriorityNow
			}
			name, err = d.adoptWith(upload, label, p, req.Caption)
			if err == nil && req.Interrupt {
				err = d.interrupt(name)
			}
		} else {
			name, err = d.Say(req.File, p, req.Interrupt, req.Caption)
		}
		if err != nil {
			return nil, err
		}
		q, _ := d.Queue()
		return map[string]any{"queued": Label(name), "priority": PriorityOf(name).String(), "seconds": dur.Seconds(), "in_queue": len(q)}, nil
	})
	handle("/idle", http.MethodPost, func(r *http.Request) (any, error) {
		n, err := d.Idle()
		return map[string]any{"removed": n}, err
	})
	handle("/skip", http.MethodPost, func(r *http.Request) (any, error) {
		return map[string]any{"ok": true}, d.Skip()
	})
	handle("/caption", http.MethodPost, func(r *http.Request) (any, error) {
		var req struct {
			Text string `json:"text"`
		}
		if err := readJSON(r, &req); err != nil {
			return nil, err
		}
		return map[string]any{"caption": req.Text}, d.SetCaption(req.Text)
	})
	handle("/image", http.MethodPost, func(r *http.Request) (any, error) {
		var req struct {
			File  string `json:"file"`
			Clear bool   `json:"clear"`
		}
		if err := readJSON(r, &req); err != nil {
			return nil, err
		}
		if req.Clear {
			return map[string]any{"image": ""}, d.ClearImage()
		}
		b, err := bin()
		if err != nil {
			return nil, err
		}
		size := tools.size.Load()
		if _, err := decodeFrame(r.Context(), b, req.File, size[0], size[1]); err != nil {
			return nil, fmt.Errorf("cannot show %s: %v", req.File, err)
		}
		return map[string]any{"image": filepath.Base(req.File)}, d.SetImage(req.File)
	})
	handle("/bgm", http.MethodPost, func(r *http.Request) (any, error) {
		var req struct {
			File   string   `json:"file"`
			Volume *float64 `json:"volume"`
			Duck   *float64 `json:"duck"`
			Clear  bool     `json:"clear"`
		}
		if err := readJSON(r, &req); err != nil {
			return nil, err
		}
		if req.Clear {
			return map[string]any{"bgm": ""}, d.ClearBGM()
		}
		set, err := d.ReadBGM()
		if err != nil {
			set = DefaultBGM
		}
		if req.Volume != nil {
			set.Volume = *req.Volume
		}
		if req.Duck != nil {
			set.Duck = *req.Duck
		}
		if err := set.Check(); err != nil {
			return nil, err
		}
		if req.File == "" {
			if set.Name == "" {
				return nil, errors.New(`give "file", the music to play`)
			}
			return set, d.WriteBGM(set)
		}
		b, err := bin()
		if err != nil {
			return nil, err
		}
		if _, err := CheckSound(r.Context(), b, req.File); err != nil {
			return nil, fmt.Errorf("cannot play %s: %v", req.File, err)
		}
		if err := d.SetBGM(req.File, set); err != nil {
			return nil, err
		}
		set.Name = filepath.Base(req.File)
		return set, nil
	})
	return mux
}

// Check refuses a volume or duck level outside 0..1.
func (s BGMSettings) Check() error {
	if s.Volume < 0 || s.Volume > 1 {
		return fmt.Errorf("volume %.2f: give 0 to 1", s.Volume)
	}
	if s.Duck < 0 || s.Duck > 1 {
		return fmt.Errorf("duck %.2f: give 0 to 1 (the share of the volume kept while talking)", s.Duck)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := json.Marshal(v)
	w.Write(append(b, '\n'))
}
