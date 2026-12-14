// Package chat reads the comments of a live stream: YouTube now, and other platforms later through the same Source.
//
// A command run by an agent asks for the comments after a time and gets them, waiting while there are none. Each
// chat keeps a small store on disk with the comments seen so far and where to read on from, so that runs one after
// the other neither read the same page twice nor spend more of an API's quota than the platform asks for, and so that
// two agents asking at once share one poll.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Author is who wrote a comment.
type Author struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Owner     bool   `json:"owner,omitempty"`
	Moderator bool   `json:"moderator,omitempty"`
	Member    bool   `json:"member,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
}

// Message is one comment, or another event that shows in the chat, such as a Super Chat or a new member.
type Message struct {
	Platform string    `json:"platform"`
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Kind     string    `json:"kind"` // text, superchat, sticker, member, milestone, gift
	Author   Author    `json:"author"`
	Text     string    `json:"text"`
	Amount   string    `json:"amount,omitempty"` // as the platform shows it, such as ¥500
}

// Batch is what one poll of a chat brings.
type Batch struct {
	Messages []Message
	Cursor   string        // where the next poll reads on from
	Wait     time.Duration // how long the platform asks to wait before the next poll
	Ended    bool          // the chat has ended and nothing more will come
}

// Source reads one chat.
type Source interface {
	// Key names the chat, for its store on disk.
	Key() string
	// Poll reads what came after cursor; an empty cursor reads the most recent messages.
	Poll(ctx context.Context, cursor string) (Batch, error)
}

// ErrEnded says that the chat has ended.
var ErrEnded = errors.New("the live chat has ended")

// Permanent marks an error that waiting does not fix, such as a refused API key or a quota that is used up.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }
func (p Permanent) Unwrap() error { return p.Err }

// keep is how many messages the store holds, the newest ones.
const keep = 2000

type store struct {
	Cursor   string    `json:"cursor"`
	PolledAt time.Time `json:"polled_at"`
	WaitMS   int64     `json:"wait_ms"`
	Ended    bool      `json:"ended,omitempty"`
	Messages []Message `json:"messages"`
}

// Options say what to fetch.
type Options struct {
	Since   time.Time     // comments after this time
	Timeout time.Duration // how long to wait for one; 0 waits until there is one
	Once    bool          // poll once and return what there is, even nothing
	MinWait time.Duration // the shortest wait between polls, whatever the platform says
	// Notify is told about polls that failed and are being tried again.
	Notify func(format string, args ...any)
}

// Fetch returns the messages of src after opts.Since, oldest first. It polls when the platform allows it and waits
// while there is nothing new. When the time runs out with nothing new, it returns no messages and no error.
func Fetch(ctx context.Context, dir string, src Source, opts Options) ([]Message, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	base := filepath.Join(dir, safeName(src.Key()))
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	notify := opts.Notify
	if notify == nil {
		notify = func(string, ...any) {}
	}
	failures := 0
	for {
		out, next, err := step(ctx, base, src, opts)
		if err != nil {
			var p Permanent
			if errors.As(err, &p) || errors.Is(err, ErrEnded) || ctx.Err() != nil {
				if ctx.Err() != nil && opts.Timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return nil, nil
				}
				return nil, err
			}
			if opts.Once {
				return nil, err
			}
			failures++
			next = backoff(failures)
			notify("could not read the chat (%v); trying again in %s", err, next)
		} else {
			failures = 0
		}
		if len(out) > 0 || opts.Once && err == nil {
			return out, nil
		}
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
			t.Stop()
			if opts.Timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, nil
			}
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

func backoff(n int) time.Duration {
	d := time.Second << min(n, 5)
	return min(d, 30*time.Second)
}

// step polls if it is time to, and returns what the store has after since and how long to wait before the next try.
func step(ctx context.Context, base string, src Source, opts Options) ([]Message, time.Duration, error) {
	unlock, err := lock(base + ".lock")
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	st, err := load(base + ".json")
	if err != nil {
		return nil, 0, err
	}
	wait := max(time.Duration(st.WaitMS)*time.Millisecond, opts.MinWait)
	due := st.PolledAt.Add(wait)
	now := time.Now()
	if !st.Ended && !now.Before(due) {
		b, err := src.Poll(ctx, st.Cursor)
		if err != nil {
			return nil, 0, err
		}
		st.merge(b.Messages)
		st.Cursor = b.Cursor
		st.PolledAt = time.Now()
		st.WaitMS = b.Wait.Milliseconds()
		st.Ended = b.Ended
		if err := save(base+".json", st); err != nil {
			return nil, 0, err
		}
		wait = max(b.Wait, opts.MinWait)
		due = st.PolledAt.Add(wait)
	}
	out := after(st.Messages, opts.Since)
	if len(out) == 0 && st.Ended {
		return nil, 0, ErrEnded
	}
	return out, max(time.Until(due), 100*time.Millisecond), nil
}

func (s *store) merge(ms []Message) {
	seen := make(map[string]bool, len(s.Messages))
	for _, m := range s.Messages {
		seen[m.ID] = true
	}
	for _, m := range ms {
		if !seen[m.ID] {
			s.Messages = append(s.Messages, m)
			seen[m.ID] = true
		}
	}
	sort.SliceStable(s.Messages, func(i, j int) bool { return s.Messages[i].Time.Before(s.Messages[j].Time) })
	if len(s.Messages) > keep {
		s.Messages = s.Messages[len(s.Messages)-keep:]
	}
}

func after(ms []Message, since time.Time) []Message {
	var out []Message
	for _, m := range ms {
		if m.Time.After(since) {
			out = append(out, m)
		}
	}
	return out
}

func load(path string) (store, error) {
	var st store
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return store{}, nil // a damaged store starts again from the newest messages
	}
	return st, nil
}

func save(path string, st store) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".chat-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 || strings.HasPrefix(b.String(), ".") {
		return "_" + b.String()
	}
	return b.String()
}

// ParseSince reads a time given on the command line: RFC 3339 (2026-12-14T09:58:01Z, or with a +09:00 offset), a
// date and time in the local zone (2026-12-14 18:58:01), a time of day today (18:58 or 18:58:01), Unix seconds or
// milliseconds, a length of time ago (5m, 1h30m), or "now".
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "now" {
		return now, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return t, nil
		}
	}
	for _, layout := range []string{"15:04:05.999999999", "15:04"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			y, m, d := now.Date()
			return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), now.Location()), nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		if n > 1e11 { // milliseconds
			return time.UnixMilli(n), nil
		}
		return time.Unix(n, 0), nil
	}
	if d, err := time.ParseDuration(strings.TrimPrefix(s, "-")); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("cannot read %q as a time: give RFC 3339 (2026-12-14T09:58:01Z), a local time (18:58:01), Unix seconds, a length of time ago (5m) or now", s)
}
