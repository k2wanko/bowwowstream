package live

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Priority orders the queue: a lower value plays first, and within one priority the queue keeps the order sounds
// were added in.
type Priority int

const (
	PriorityNow     Priority = 0 // an interruption: it stops what is playing and goes first
	PriorityReply   Priority = 1 // a reply in a conversation
	PriorityComment Priority = 2 // a reply to a comment (the default)
	PriorityChat    Priority = 3 // small talk, filler
)

// PriorityNames are the names "play --priority" takes, highest first.
var PriorityNames = []string{"reply", "comment", "chat"}

// ParsePriority reads a priority by name; "" is PriorityComment.
func ParsePriority(s string) (Priority, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "comment", "normal":
		return PriorityComment, nil
	case "reply", "conversation", "high":
		return PriorityReply, nil
	case "chat", "small-talk", "low":
		return PriorityChat, nil
	case "now", "interrupt":
		return PriorityNow, nil
	}
	return 0, fmt.Errorf("priority %q: give reply, comment or chat", s)
}

func (p Priority) String() string {
	switch p {
	case PriorityNow:
		return "now"
	case PriorityReply:
		return "reply"
	case PriorityChat:
		return "chat"
	}
	return "comment"
}

// A queue entry's file name is "P-NNNNNNNNNNNNNNNNNNN-label": its priority, the time it was added in nanoseconds,
// and the name it was given. Names from before priorities ("NNN...-label") count as PriorityComment.
func parseName(name string) (Priority, string, string) {
	if len(name) > 22 && name[1] == '-' && name[21] == '-' && name[0] >= '0' && name[0] <= '9' {
		return Priority(name[0] - '0'), name[2:21], name[22:]
	}
	if i := strings.IndexByte(name, '-'); i == 19 {
		return PriorityComment, name[:19], name[20:]
	}
	return PriorityComment, "", name
}

// Label is a queue entry's name as the user gave it.
func Label(name string) string {
	_, _, l := parseName(name)
	return l
}

// PriorityOf is the priority a queue entry was added with.
func PriorityOf(name string) Priority {
	p, _, _ := parseName(name)
	return p
}

var (
	stampMu   sync.Mutex
	lastStamp int64
)

// stamp is the time now in nanoseconds, never the same twice in this process, so that two sounds added at once
// keep their order.
func stamp() int64 {
	stampMu.Lock()
	defer stampMu.Unlock()
	n := time.Now().UnixNano()
	if n <= lastStamp {
		n = lastStamp + 1
	}
	lastStamp = n
	return n
}

func queueName(p Priority, src string) string {
	return strconv.Itoa(int(p)) + "-" + fmt.Sprintf("%019d", stamp()) + "-" + sanitize(filepath.Base(src))
}

// Enqueue copies the sound at src to the queue with PriorityComment and returns its name there.
func (d Dir) Enqueue(src string) (string, error) { return d.EnqueueWith(src, PriorityComment, "") }

// EnqueueWith copies the sound at src to the queue with priority p; caption, when not "", is drawn while it plays.
func (d Dir) EnqueueWith(src string, p Priority, caption string) (string, error) {
	name := queueName(p, src)
	if caption != "" {
		// The caption is written first, so the daemon never sees the sound without it.
		if err := writeAtomic(d.captionSidecar(name), []byte(caption), 0o600); err != nil {
			return "", err
		}
	}
	if err := copyAtomic(src, filepath.Join(d.QueueDir(), name)); err != nil {
		os.Remove(d.captionSidecar(name))
		return "", err
	}
	return name, nil
}

func (d Dir) captionSidecar(name string) string {
	return filepath.Join(d.QueueDir(), "."+name+".caption")
}

// QueueCaption is the caption to draw while the entry plays, if it has one.
func (d Dir) QueueCaption(name string) (string, bool) {
	b, err := os.ReadFile(d.captionSidecar(name))
	return string(b), err == nil
}

// Say queues a sound; with interrupt it goes first and stops the sound playing now (with a short fade).
func (d Dir) Say(src string, p Priority, interrupt bool, caption string) (string, error) {
	if interrupt {
		p = PriorityNow
	}
	name, err := d.EnqueueWith(src, p, caption)
	if err != nil {
		return "", err
	}
	if interrupt {
		return name, d.interrupt(name)
	}
	return name, nil
}

// Queue lists the sounds waiting in the order they will play (the one playing is among them).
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
	sort.Slice(names, func(i, j int) bool {
		pi, ti, li := parseName(names[i])
		pj, tj, lj := parseName(names[j])
		if pi != pj {
			return pi < pj
		}
		if ti != tj {
			return ti < tj
		}
		return li < lj
	})
	return names, nil
}

// removeEntry deletes a queue entry and its caption.
func (d Dir) removeEntry(name string) {
	os.Remove(filepath.Join(d.QueueDir(), name))
	os.Remove(d.captionSidecar(name))
}

// ClearQueue removes every sound waiting, and stops the one playing.
func (d Dir) ClearQueue() (int, error) {
	names, err := d.Queue()
	for _, n := range names {
		d.removeEntry(n)
	}
	if len(names) > 0 {
		_ = d.Skip() // the one playing is still open in the decoder
	}
	return len(names), err
}

// Idle stops talking: it empties the queue and fades out the sound playing, so the avatar goes back to idle.
func (d Dir) Idle() (int, error) { return d.ClearQueue() }

// Skip asks the daemon to stop the sound playing now.
func (d Dir) Skip() error { return writeAtomic(d.SkipFile(), nil, 0o600) }

// interrupt asks the daemon to stop the sound playing now unless it is keep, the sound that interrupts.
func (d Dir) interrupt(keep string) error {
	return writeAtomic(d.SkipFile(), []byte("keep "+keep+"\n"), 0o600)
}

// takeSkip reads and removes a skip request; keep is the entry it must not stop.
func (d Dir) takeSkip() (requested bool, keep string) {
	b, err := os.ReadFile(d.SkipFile())
	if err != nil {
		return false, ""
	}
	os.Remove(d.SkipFile())
	s := strings.TrimSpace(string(b))
	if k, ok := strings.CutPrefix(s, "keep "); ok {
		return true, k
	}
	return true, ""
}
