package main

// Talking: sounds by priority with interruptions, going back to idle, the avatar, background music, and a
// command loop on standard input for programs that would rather keep one process open.

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/k2wanko/bowwowstream/internal/live"
)

func runPlay(args []string) error { return playOrSay("play", args) }
func runSay(args []string) error  { return playOrSay("say", args) }

func playOrSay(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	prio := fs.String("priority", "", "reply, comment or chat: replies play before comments, comments before chat (default comment)")
	fs.StringVar(prio, "p", "", "short for --priority")
	now := fs.Bool("now", false, "interrupt: fade out what is playing and play this at once")
	fs.BoolVar(now, "interrupt", false, "the same as --now")
	caption := fs.String("caption", "", "draw this caption while it plays, and take it away after")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: bowwowstream %s [--priority reply|comment|chat] [--now] [--caption TEXT] FILE...\n\n"+
			"Queues sounds (WAV, MP3, or anything ffmpeg plays). Each is decoded in full first, so a broken file is\n"+
			"refused here. The avatar talks while they play.\n\n", cmd)
		fs.PrintDefaults()
	}
	files, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fs.Usage()
		return errors.New("give a sound file")
	}
	if cmd == "say" && len(files) > 1 {
		return errors.New("say takes one file; use play for several")
	}
	if *now && len(files) > 1 {
		return errors.New("--now takes one file")
	}
	p, err := live.ParsePriority(*prio)
	if err != nil {
		return err
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	plan, err := planForChecks(d)
	if err != nil {
		return err
	}
	var total time.Duration
	for _, f := range files {
		dur, err := live.CheckSound(context.Background(), plan.FFmpeg, f)
		if err != nil {
			return fmt.Errorf("cannot play %s: %v", f, err)
		}
		total += dur
	}
	for _, f := range files {
		if _, err := d.Say(f, p, *now, *caption); err != nil {
			return err
		}
	}
	q, _ := d.Queue()
	what := fmt.Sprintf("queued %d", len(files))
	if len(files) == 1 {
		what = "queued " + files[0]
	}
	if *now {
		what = "playing now: " + files[0]
		p = live.PriorityNow
	}
	fmt.Printf("%s (%s, %.1f s); %d in the queue%s\n", what, p, total.Seconds(), len(q), notRunningNote(d))
	return nil
}

func runIdle(args []string) error {
	if len(args) > 0 {
		return errors.New("idle takes no arguments")
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	n, err := d.Idle()
	if err != nil {
		return err
	}
	fmt.Printf("idle: removed %d from the queue\n", n)
	return nil
}

func runAvatar(args []string) error {
	d, err := liveDir()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		if name := d.AvatarLabel(); name != "" {
			fmt.Printf("avatar: %s\n", name)
		} else {
			fmt.Println("avatar: none; showing the picture (bowwowstream avatar DIR)")
		}
		return nil
	case len(args) == 1 && (args[0] == "--clear" || args[0] == "-clear"):
		if err := d.ClearAvatar(); err != nil {
			return err
		}
		fmt.Println("avatar: none; showing the picture")
		return nil
	case len(args) == 2 && args[0] == "check":
		a, err := checkAvatar(d, args[1])
		if err != nil {
			return err
		}
		if p := a.Problems(); len(p) > 0 {
			return fmt.Errorf("%d problem(s); fix them before using this avatar", len(p))
		}
		fmt.Println("the avatar is ready to use")
		return nil
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		a, err := checkAvatar(d, args[0])
		if err != nil {
			return err
		}
		if p := a.Problems(); len(p) > 0 {
			return fmt.Errorf("%d problem(s); the avatar was not changed", len(p))
		}
		if err := d.InstallAvatar(args[0]); err != nil {
			return err
		}
		fmt.Printf("avatar: %s%s\n", a.Name, notRunningNote(d))
		return nil
	}
	return errors.New("usage: bowwowstream avatar DIR | avatar check DIR | avatar --clear")
}

// checkAvatar decodes the pack at the stream's size and prints what it found.
func checkAvatar(d live.Dir, dir string) (*live.Avatar, error) {
	plan, err := planForChecks(d)
	if err != nil {
		return nil, err
	}
	w, h, fps, _, _, _ := plan.Settings.Resolve()
	fmt.Printf("checking %s for %dx%d at %d fps\n", dir, w, h, fps)
	a, err := live.LoadAvatar(context.Background(), plan.FFmpeg, dir, w, h, fps)
	if err != nil {
		return nil, err
	}
	for _, f := range a.Findings {
		fmt.Printf("  %-8s %s\n", f.Level, f.Text)
	}
	return a, nil
}

func runBGM(args []string) error {
	fs := flag.NewFlagSet("bgm", flag.ContinueOnError)
	volume := fs.Float64("volume", live.DefaultBGM.Volume, "how loud, 0 to 1")
	duck := fs.Float64("duck", live.DefaultBGM.Duck, "the share of that volume kept while talking, 0 to 1")
	clearIt := fs.Bool("clear", false, "stop the music")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: bowwowstream bgm FILE [--volume 0.3] [--duck 0.25] | bgm --volume V | bgm --clear\n\n"+
			"Loops background music under everything, turned down while talking.\n\n")
		fs.PrintDefaults()
	}
	files, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	d, err := liveDir()
	if err != nil {
		return err
	}
	if *clearIt {
		if err := d.ClearBGM(); err != nil {
			return err
		}
		fmt.Println("music: off")
		return nil
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	cur, curErr := d.ReadBGM()
	if len(files) == 0 && len(set) == 0 {
		if curErr != nil {
			fmt.Println("music: off (bowwowstream bgm FILE)")
		} else {
			fmt.Printf("music: %s at %.0f%%, %.0f%% of that while talking\n", cur.Name, cur.Volume*100, cur.Duck*100)
		}
		return nil
	}
	if len(files) > 1 {
		return errors.New("bgm takes one file")
	}
	s := live.DefaultBGM
	if curErr == nil {
		s = cur
	}
	if set["volume"] {
		s.Volume = *volume
	}
	if set["duck"] {
		s.Duck = *duck
	}
	if err := s.Check(); err != nil {
		return err
	}
	if len(files) == 0 {
		if curErr != nil {
			return errors.New("no music is set; give a file")
		}
		if err := d.WriteBGM(s); err != nil {
			return err
		}
	} else {
		plan, err := planForChecks(d)
		if err != nil {
			return err
		}
		if _, err := live.CheckSound(context.Background(), plan.FFmpeg, files[0]); err != nil {
			return fmt.Errorf("cannot play %s: %v", files[0], err)
		}
		if err := d.SetBGM(files[0], s); err != nil {
			return err
		}
		s, _ = d.ReadBGM()
	}
	fmt.Printf("music: %s at %.0f%%, %.0f%% of that while talking%s\n", s.Name, s.Volume*100, s.Duck*100, notRunningNote(d))
	return nil
}

// runControl reads commands from standard input, one per line, and answers each with lines of its own output,
// then "ok" or "error: ...". It is the same as running the commands one by one.
func runControl(args []string) error {
	if len(args) > 0 {
		return errors.New("control takes no arguments; it reads commands from standard input")
	}
	return controlLoop(os.Stdin, os.Stdout)
}

var controlCommands = map[string]func([]string) error{
	"say": runSay, "play": runPlay, "idle": runIdle, "skip": runSkip, "queue": runQueue, "caption": runCaption,
	"image": runImage, "avatar": runAvatar, "bgm": runBGM,
	"status": func(a []string) error {
		d, err := live.DefaultDir()
		if err != nil {
			return err
		}
		if err := printStatus(d, true); err != nil && !errors.Is(err, errNotRunning) {
			return err
		}
		return nil
	},
}

func controlLoop(in io.Reader, out io.Writer) error {
	s := bufio.NewScanner(in)
	s.Buffer(make([]byte, 64<<10), 1<<20)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		words, err := splitWords(line)
		if err == nil && (words[0] == "quit" || words[0] == "exit") {
			fmt.Fprintln(out, "ok")
			return nil
		}
		if err == nil {
			f, found := controlCommands[words[0]]
			if !found {
				err = fmt.Errorf("unknown command %q; use say, play, idle, skip, queue, caption, image, avatar, bgm, status or quit", words[0])
			} else {
				err = f(words[1:])
			}
		}
		if err != nil {
			fmt.Fprintf(out, "error: %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		} else {
			fmt.Fprintln(out, "ok")
		}
		if f, ok := out.(*os.File); ok {
			f.Sync()
		}
	}
	return s.Err()
}

// splitWords splits a line like a shell: on spaces, with "double" or 'single' quotes around words with spaces.
func splitWords(line string) ([]string, error) {
	var words []string
	var cur strings.Builder
	in := false
	var quote rune
	have := false
	for _, r := range line {
		switch {
		case in && r == quote:
			in = false
		case in:
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			in, quote, have = true, r, true
		case r == ' ' || r == '\t':
			if have {
				words = append(words, cur.String())
				cur.Reset()
				have = false
			}
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if in {
		return nil, errors.New("a quote is not closed")
	}
	if have {
		words = append(words, cur.String())
	}
	if len(words) == 0 {
		return nil, errors.New("empty line")
	}
	return words, nil
}
