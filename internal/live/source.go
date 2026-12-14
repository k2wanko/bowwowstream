package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// pcmSource decodes a sound with ffmpeg into memory ahead of playback, up to limit bytes, so that playback never
// waits on the decoder: the audio clock takes what is there and plays silence when there is nothing. A short
// sound is decoded whole before it starts, which is also the check that all of it decodes.
type pcmSource struct {
	name  string
	limit int

	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte // decoded and not yet taken
	done     bool   // the decoder has finished
	closed   bool
	err      error
	total    int64     // bytes decoded so far
	lastData time.Time // when the decoder last gave something
	started  time.Time

	cmd    *exec.Cmd
	stderr strings.Builder
}

func startSource(ctx context.Context, bin string, args []string, name string, limit int) *pcmSource {
	s := &pcmSource{name: name, limit: limit, started: time.Now(), lastData: time.Now()}
	s.cond = sync.NewCond(&s.mu)
	s.cmd = exec.CommandContext(ctx, bin, args...)
	s.cmd.Stderr = &lockedWriter{mu: &s.mu, b: &s.stderr}
	out, err := s.cmd.StdoutPipe()
	if err == nil {
		err = s.cmd.Start()
	}
	if err != nil {
		s.done, s.err, s.cmd = true, err, nil
		return s
	}
	go s.read(out)
	return s
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.b.Len() < 4096 {
		w.b.Write(p)
	}
	return len(p), nil
}

func (s *pcmSource) read(out io.Reader) {
	piece := make([]byte, 32<<10)
	for {
		n, err := out.Read(piece)
		s.mu.Lock()
		if n > 0 && !s.closed {
			s.buf = append(s.buf, piece[:n]...)
			s.total += int64(n)
			s.lastData = time.Now()
		}
		for !s.closed && err == nil && len(s.buf) >= s.limit {
			s.cond.Wait()
		}
		closed := s.closed
		s.mu.Unlock()
		if err != nil || closed {
			break
		}
	}
	werr := s.cmd.Wait()
	s.mu.Lock()
	s.done = true
	if werr != nil && !s.closed {
		if msg := strings.TrimSpace(s.stderr.String()); msg != "" {
			s.err = fmt.Errorf("%v: %s", werr, msg)
		} else {
			s.err = werr
		}
	}
	s.cond.Broadcast()
	s.mu.Unlock()
}

// take copies up to len(p) decoded bytes into p without waiting, and says whether the sound has ended (decoded
// and all taken).
func (s *pcmSource) take(p []byte) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	if len(s.buf) == 0 {
		s.buf = nil // let the memory go
	}
	s.cond.Broadcast()
	return n, s.done && len(s.buf) == 0
}

// ready says whether playback can start: min bytes are waiting, or the decoder has finished.
func (s *pcmSource) ready(min int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buf) >= min || s.done
}

// buffered is a copy of what is decoded and waiting, at most max bytes.
func (s *pcmSource) peek(max int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.buf[:min(max, len(s.buf))]...)
}

// stalled says whether the decoder has given nothing for d while nothing is waiting.
func (s *pcmSource) stalled(d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.done && len(s.buf) == 0 && time.Since(s.lastData) > d
}

// result is the decoder's error, and how much it decoded; valid once it is done.
func (s *pcmSource) result() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total, s.err
}

func (s *pcmSource) finished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// close stops the decoder; SIGKILL, because it may be blocked writing sound nobody reads.
func (s *pcmSource) close() {
	s.mu.Lock()
	s.closed = true
	s.buf = nil
	s.cond.Broadcast()
	cmd := s.cmd
	done := s.done
	s.mu.Unlock()
	if cmd != nil && !done && cmd.Process != nil {
		cmd.Process.Kill()
	}
}

var errNoSound = errors.New("it has no sound")
