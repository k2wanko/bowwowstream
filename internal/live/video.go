package live

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// stage is what the picture shows: the avatar when there is one, else the picture set with "image". The audio
// clock tells it whether the avatar is talking and how open the mouth is.
type stage struct {
	w, h    int
	image   atomic.Pointer[[]byte]
	avatar  atomic.Pointer[Avatar]
	talking atomic.Bool
	mouth   atomic.Int32

	cur  *clip
	idx  int
	work []byte

	// What the watchers last loaded, so that a new life of the encoder does not decode them again.
	imageKey, avatarKey string
}

func newStage(w, h int) *stage {
	s := &stage{w: w, h: h, work: make([]byte, w*h*3/2)}
	black := blackFrame(w, h)
	s.image.Store(&black)
	return s
}

func (s *stage) thresholds() []float64 {
	if a := s.avatar.Load(); a != nil && len(a.Mouth) > 0 {
		return a.Thresholds
	}
	return nil
}

// frame is the next picture to send. It belongs to the stage until the next call.
func (s *stage) frame() []byte {
	a := s.avatar.Load()
	if a == nil || a.Idle == nil {
		s.cur = nil
		return *s.image.Load()
	}
	talking := s.talking.Load()
	c := a.Idle
	if talking && a.Talk != nil {
		c = a.Talk
	}
	if c != s.cur {
		// Each clip starts from its first frame, which is where it was made to join the other.
		s.cur, s.idx = c, 0
	}
	f := c.frames[s.idx%len(c.frames)]
	s.idx++
	if !talking || len(a.Mouth) == 0 {
		return f
	}
	level := int(s.mouth.Load())
	level = max(0, min(level, len(a.Mouth)-1))
	copy(s.work, f)
	blend(s.work, s.w, s.h, a.Mouth[level])
	return s.work
}

// feedVideo writes a picture fps times a second, on a schedule kept from the start, so that the frame count and
// the clock stay together; lastWrite is set after every write, for the watchdog.
func feedVideo(ctx context.Context, w io.Writer, sg *stage, fps int, lastWrite *atomic.Int64) {
	start := time.Now()
	for n := int64(0); ; n++ {
		due := start.Add(time.Duration(n) * time.Second / time.Duration(fps))
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		} else if ctx.Err() != nil {
			return
		}
		if _, err := w.Write(sg.frame()); err != nil {
			return
		}
		lastWrite.Store(time.Now().UnixNano())
	}
}

// watchImage loads the picture again whenever its file changes.
func watchImage(ctx context.Context, d Dir, bin string, sg *stage, logf func(string, ...any)) {
	seen := sg.imageKey
	defer func() { sg.imageKey = seen }()
	for {
		key := ""
		if fi, err := os.Stat(d.ImageFile()); err == nil {
			key = fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
		}
		if key != seen {
			seen = key
			if key == "" {
				b := blackFrame(sg.w, sg.h)
				sg.image.Store(&b)
			} else if b, err := decodeFrame(ctx, bin, d.ImageFile(), sg.w, sg.h); err != nil {
				if ctx.Err() == nil {
					logf("could not show the picture %s: %v", d.ImageLabel(), err)
				}
			} else {
				sg.image.Store(&b)
				logf("showing %s", d.ImageLabel())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// watchAvatar decodes the avatar again whenever its pack changes; the old one stays on screen until the new one
// is ready, and one that fails its check is not used.
func watchAvatar(ctx context.Context, d Dir, bin string, sg *stage, fps int, st *keeper, logf func(string, ...any)) {
	seen := sg.avatarKey
	defer func() { sg.avatarKey = seen }()
	if a := sg.avatar.Load(); a != nil {
		name := a.Name
		st.set(func(s *Status) { s.Avatar = name })
	}
	for {
		key := ""
		if fi, err := os.Stat(filepath.Join(d.AvatarDir(), AvatarFile)); err == nil {
			key = fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
		}
		if key != seen {
			seen = key
			if key == "" {
				if sg.avatar.Swap(nil) != nil {
					logf("avatar off; showing the picture")
				}
				st.set(func(s *Status) { s.Avatar = "" })
			} else {
				started := time.Now()
				a, err := LoadAvatar(ctx, bin, d.AvatarDir(), sg.w, sg.h, fps)
				switch {
				case ctx.Err() != nil:
					seen = "" // load it again next time
					return
				case err != nil:
					logf("could not load the avatar: %v", err)
				case len(a.Problems()) > 0:
					logf("could not use the avatar %s: %s", a.Name, a.Problems()[0])
				default:
					sg.avatar.Store(a)
					name := a.Name
					st.set(func(s *Status) { s.Avatar = name })
					logf("avatar %s ready in %s (%d MB of frames)", a.Name, time.Since(started).Round(time.Millisecond), a.Bytes>>20)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
