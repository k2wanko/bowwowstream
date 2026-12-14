package main

// comments: the comments of a live stream, for an agent that runs a command, reads what came since a time, and
// runs it again. YouTube now; other platforms take the same options under their own name.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/k2wanko/bowwowstream/internal/chat"
)

// platforms lists what comments can read, and what is planned.
var platforms = []struct{ name, state string }{
	{"youtube", "ready: public live chats, with a YouTube Data API v3 key"},
	{"twitch", "planned"},
	{"x", "planned"},
}

const commentsUsage = `usage:
  bowwowstream comments [PLATFORM] [options]        print the comments after --since, waiting while there are none
  bowwowstream comments PLATFORM key                read the platform's API key from standard input and keep it
  bowwowstream comments platforms                   list the platforms

PLATFORM is youtube for now; it can be left out once used. Which stream to read is given once and kept:
  bowwowstream comments youtube --video https://www.youtube.com/watch?v=VIDEO_ID
  bowwowstream comments youtube --channel @handle   (finds the channel's live stream)
and then:
  bowwowstream comments --since 2026-12-14T18:58:01.123+09:00

Each comment is one line: its time, who wrote it, and what they wrote. Pass the time of the last line as --since next
time, or leave --since out to get what came after the last comment this command printed.

`

func runComments(ctx context.Context, args []string) error {
	dir, err := commentsDir()
	if err != nil {
		return err
	}
	platform := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		platform, args = args[0], args[1:]
	}
	switch platform {
	case "platforms":
		for _, p := range platforms {
			fmt.Printf("%-8s %s\n", p.name, p.state)
		}
		return nil
	case "help":
		fmt.Print(commentsUsage)
		return nil
	case "":
		b, _ := os.ReadFile(filepath.Join(dir, "platform"))
		platform = strings.TrimSpace(string(b))
		if platform == "" {
			platform = "youtube"
		}
	}
	switch platform {
	case "youtube":
	case "twitch", "x":
		return fmt.Errorf("%s is planned but not ready yet; youtube is", platform)
	default:
		return fmt.Errorf("comments cannot read %q; run \"bowwowstream comments platforms\"", platform)
	}
	pdir := filepath.Join(dir, platform)
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "key" {
		return saveAPIKey(pdir, args[1:])
	}
	if err := writeFileAtomic(filepath.Join(dir, "platform"), []byte(platform+"\n"), 0o600); err != nil {
		return err
	}
	return youtubeComments(ctx, pdir, args)
}

func commentsDir() (string, error) {
	d, err := liveDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(string(d), "comments"), nil
}

// saveAPIKey keeps a key read from standard input, so that it is in no command line and no shell history.
func saveAPIKey(pdir string, args []string) error {
	fs := flag.NewFlagSet("comments key", flag.ContinueOnError)
	clear := fs.Bool("clear", false, "forget the key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := filepath.Join(pdir, "api.key")
	if *clear {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Println("forgot the API key")
		return nil
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintln(os.Stderr, "paste the API key and press Enter:")
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	key := strings.TrimSpace(line)
	if key == "" || strings.ContainsAny(key, " \t") {
		return errors.New("give the API key on standard input, for example: bowwowstream comments youtube key < key.txt")
	}
	if err := writeFileAtomic(path, []byte(key+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Printf("kept the API key in %s (readable only by you)\n", path)
	return nil
}

// apiKey takes the key from --api-key-file, then the environment, then the kept file.
func apiKey(pdir, file, env string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	if k := strings.TrimSpace(os.Getenv(env)); k != "" {
		return k, nil
	}
	b, err := os.ReadFile(filepath.Join(pdir, "api.key"))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no API key: keep one with \"bowwowstream comments youtube key < key.txt\", or set %s", env)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// youtubeBase is the API's address; tests change it.
var youtubeBase = ""

// ytTarget is the stream that is read, kept between runs.
type ytTarget struct {
	Channel string `json:"channel,omitempty"`
	Video   string `json:"video,omitempty"`
	Title   string `json:"title,omitempty"`
	ChatID  string `json:"chat_id"`
}

// lastPrinted is the time of the newest comment printed for a chat, the default --since of the next run.
type lastPrinted struct {
	ChatID string    `json:"chat_id"`
	Time   time.Time `json:"time"`
}

func youtubeComments(ctx context.Context, pdir string, args []string) error {
	fs := flag.NewFlagSet("comments youtube", flag.ContinueOnError)
	since := fs.String("since", "", "print comments after this time: RFC 3339, a local time (18:58:01), Unix seconds, a length of time ago (5m) or now\n(default: after the last comment printed for this stream, or now)")
	video := fs.String("video", "", "the live stream to read: its video ID or address (kept for later runs)")
	channel := fs.String("channel", "", "read the stream the channel is live on now: its ID (UC...), handle (@name) or address (kept for later runs)")
	chatID := fs.String("chat", "", "the live chat ID, if you have it")
	timeout := fs.Duration("timeout", 0, "give up waiting after this long, printing nothing (default: wait until a comment comes)")
	once := fs.Bool("once", false, "read once and print what there is, even nothing; do not wait")
	asJSON := fs.Bool("json", false, "print one JSON object per comment")
	maxN := fs.Int("max", 0, "print at most this many, the newest (default: all)")
	keyFile := fs.String("api-key-file", "", "read the API key from this file (default: $YOUTUBE_API_KEY, then the kept key)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), commentsUsage)
		fs.PrintDefaults()
	}
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected %q", rest[0])
	}
	given := 0
	for _, s := range []string{*video, *channel, *chatID} {
		if s != "" {
			given++
		}
	}
	if given > 1 {
		return errors.New("give one of --video, --channel and --chat")
	}
	key, err := apiKey(pdir, *keyFile, "YOUTUBE_API_KEY")
	if err != nil {
		return err
	}
	yt := &chat.YouTube{APIKey: key, Base: youtubeBase}
	targetFile := filepath.Join(pdir, "target.json")
	var saved ytTarget
	if b, err := os.ReadFile(targetFile); err == nil {
		json.Unmarshal(b, &saved)
	}
	t, fresh, err := resolveYouTube(ctx, yt, saved, *video, *channel, *chatID)
	if err != nil {
		return err
	}
	if t != saved {
		b, _ := json.Marshal(t)
		if err := writeFileAtomic(targetFile, b, 0o600); err != nil {
			return err
		}
		if t.Title != "" {
			fmt.Fprintf(os.Stderr, "reading the chat of %q (%s)\n", t.Title, t.Video)
		}
	}

	lastFile := filepath.Join(pdir, "last.json")
	now := time.Now()
	var from time.Time
	if *since != "" {
		if from, err = chat.ParseSince(*since, now); err != nil {
			return err
		}
	} else {
		from = now
		var lp lastPrinted
		if b, err := os.ReadFile(lastFile); err == nil && json.Unmarshal(b, &lp) == nil && lp.ChatID == t.ChatID {
			from = lp.Time
		}
	}

	opts := chat.Options{Since: from, Timeout: *timeout, Once: *once, MinWait: 2 * time.Second,
		Notify: func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }}
	yt.ChatID = t.ChatID
	msgs, err := chat.Fetch(ctx, pdir, yt, opts)
	if errors.Is(err, chat.ErrEnded) && t.Channel != "" && !fresh {
		// The stream that was kept has ended; the channel may be live again in a new one.
		if t2, _, err2 := resolveYouTube(ctx, yt, ytTarget{}, "", t.Channel, ""); err2 == nil && t2.ChatID != t.ChatID {
			b, _ := json.Marshal(t2)
			writeFileAtomic(targetFile, b, 0o600)
			fmt.Fprintf(os.Stderr, "the stream that was kept has ended; reading the channel's new one, %q (%s)\n", t2.Title, t2.Video)
			yt.ChatID = t2.ChatID
			t = t2
			msgs, err = chat.Fetch(ctx, pdir, yt, opts)
		}
	}
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		if !*once {
			fmt.Fprintf(os.Stderr, "no new comments in %s\n", *timeout)
		}
		return nil
	}
	if *maxN > 0 && len(msgs) > *maxN {
		fmt.Fprintf(os.Stderr, "left out %d older comments\n", len(msgs)-*maxN)
		msgs = msgs[len(msgs)-*maxN:]
	}
	if err := printComments(os.Stdout, msgs, *asJSON); err != nil {
		return err
	}
	newest := msgs[len(msgs)-1].Time
	b, _ := json.Marshal(lastPrinted{ChatID: t.ChatID, Time: newest})
	writeFileAtomic(lastFile, b, 0o600)
	return nil
}

// resolveYouTube finds the chat to read from the options, or else from the kept target. fresh says it was looked up
// just now.
func resolveYouTube(ctx context.Context, yt *chat.YouTube, saved ytTarget, video, channel, chatID string) (ytTarget, bool, error) {
	switch {
	case chatID != "":
		return ytTarget{ChatID: chatID}, true, nil
	case video != "":
		id, err := chat.VideoID(video)
		if err != nil {
			return ytTarget{}, false, err
		}
		if saved.Video == id && saved.ChatID != "" {
			return ytTarget{Video: id, Title: saved.Title, ChatID: saved.ChatID}, false, nil
		}
		v, err := yt.LiveChat(ctx, id)
		if errors.Is(err, chat.ErrEnded) {
			return ytTarget{}, false, fmt.Errorf("the live stream %s has ended", id)
		}
		if err != nil {
			return ytTarget{}, false, err
		}
		return ytTarget{Video: v.ID, Title: v.Title, ChatID: v.ChatID}, true, nil
	case channel != "":
		ref, err := chat.ChannelRef(channel)
		if err != nil {
			return ytTarget{}, false, err
		}
		if (saved.Channel == ref || saved.Channel == channel) && saved.ChatID != "" {
			return saved, false, nil
		}
		cid, err := yt.ChannelID(ctx, ref)
		if err != nil {
			return ytTarget{}, false, err
		}
		vid, err := yt.LiveVideo(ctx, cid)
		if err != nil {
			return ytTarget{}, false, err
		}
		v, err := yt.LiveChat(ctx, vid)
		if err != nil {
			return ytTarget{}, false, err
		}
		return ytTarget{Channel: ref, Video: v.ID, Title: v.Title, ChatID: v.ChatID}, true, nil
	case saved.ChatID != "":
		return saved, false, nil
	}
	return ytTarget{}, false, errors.New("say which stream to read, once: --video VIDEO_ID_OR_ADDRESS or --channel @handle")
}

func printComments(w io.Writer, msgs []chat.Message, asJSON bool) error {
	bw := bufio.NewWriter(w)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	for _, m := range msgs {
		if asJSON {
			m.Time = m.Time.Local()
			if err := enc.Encode(m); err != nil {
				return err
			}
			continue
		}
		fmt.Fprintf(bw, "%s %s%s: %s\n", m.Time.Local().Format(time.RFC3339Nano), oneLine(m.Author.Name), tags(m), oneLine(m.Text))
	}
	return bw.Flush()
}

// tags says in brackets what kind of comment it is and who wrote it, when that is more than a plain viewer's comment.
func tags(m chat.Message) string {
	var t []string
	switch m.Kind {
	case "text":
	case "superchat", "sticker":
		t = append(t, strings.TrimSpace(m.Kind+" "+m.Amount))
	default:
		t = append(t, m.Kind)
	}
	if m.Author.Owner {
		t = append(t, "owner")
	}
	if m.Author.Moderator {
		t = append(t, "moderator")
	}
	if m.Author.Member {
		t = append(t, "member")
	}
	if len(t) == 0 {
		return ""
	}
	return " [" + strings.Join(t, ", ") + "]"
}

// oneLine puts a comment on one line and takes out control characters, so that what a viewer wrote cannot move the
// cursor or change the colours of the terminal it is printed on.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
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
