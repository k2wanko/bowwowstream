package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutostartAddsAndRemovesOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bashrc := filepath.Join(home, ".bashrc")
	orig := "# ~/.bashrc\ncase $- in *i*) ;; *) return;; esac\nalias ll='ls -l'\n"
	os.WriteFile(bashrc, []byte(orig), 0o644)

	for i := 0; i < 2; i++ {
		if _, err := autostart(true); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(bashrc)
	s := string(b)
	if strings.Count(s, autoBegin) != 1 {
		t.Fatalf("block added %d times:\n%s", strings.Count(s, autoBegin), s)
	}
	if !strings.HasPrefix(s, autoBegin) {
		t.Fatal("the block must come before .bashrc returns early for non-interactive shells")
	}
	p, _ := os.ReadFile(filepath.Join(home, ".profile"))
	if !strings.Contains(string(p), "resume --quiet") {
		t.Fatalf(".profile has no resume:\n%s", p)
	}
	if !autostartOn() {
		t.Fatal("autostartOn = false after adding")
	}
	if _, err := autostart(false); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(bashrc)
	if string(b) != orig {
		t.Fatalf("removing changed the rest of .bashrc:\n%q\nwant\n%q", b, orig)
	}
	if autostartOn() {
		t.Fatal("autostartOn = true after removing")
	}
}

func TestCheckInputs(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "a.wav")
	os.WriteFile(f, nil, 0o600)
	if err := checkInputs(f, "", "-", "pipe:0", "https://example.com/x.mp4"); err != nil {
		t.Fatalf("checkInputs refused good inputs: %v", err)
	}
	if err := checkInputs(filepath.Join(dir, "nope.mp4")); err == nil || !strings.Contains(err.Error(), "nope.mp4") {
		t.Fatalf("missing file: %v", err)
	}
	if err := checkInputs(dir); err == nil {
		t.Fatal("a directory was taken as an input")
	}
}

func TestParseSize(t *testing.T) {
	if w, h, err := parseSize("1280x720"); err != nil || w != 1280 || h != 720 {
		t.Fatalf("parseSize = %d %d %v", w, h, err)
	}
	for _, bad := range []string{"720p", "1281x720", "0x0", "x"} {
		if _, _, err := parseSize(bad); err == nil {
			t.Errorf("parseSize(%q) took it", bad)
		}
	}
}
