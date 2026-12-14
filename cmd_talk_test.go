package main

import (
	"strings"
	"testing"
)

func TestSplitWords(t *testing.T) {
	got, err := splitWords(`say "/tmp/a b.wav" --caption 'hello there' --now`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"say", "/tmp/a b.wav", "--caption", "hello there", "--now"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q, want %q", got, want)
	}
	if _, err := splitWords(`say "open`); err == nil {
		t.Fatal("an open quote should be an error")
	}
}

func TestControlLoop(t *testing.T) {
	t.Setenv("BOWWOW_HOME", t.TempDir())
	var out strings.Builder
	in := "# a comment\n\ncaption \"hi there\"\nnonsense\nidle\nquit\ncaption never\n"
	if err := controlLoop(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	// The commands' own output goes to standard output; the loop answers each line with ok or error.
	if s != "ok\nerror: unknown command \"nonsense\"; use say, play, idle, skip, queue, caption, image, avatar, bgm, status or quit\nok\nok\n" {
		t.Fatalf("output:\n%s", s)
	}
}
