package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The hook script runs under a stand-in for Muse's hook runtime: it must source the runtime, end with one
// "silent", and run resume (or only say what it would do in a dry run).
func TestMuseHookScript(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	dir := t.TempDir()
	runtime := filepath.Join(dir, "runtime.sh")
	os.WriteFile(runtime, []byte(`silent() { printf 'SILENT %s %s\n' "$1" "$2"; }`+"\n"), 0o644)
	fake := filepath.Join(dir, "bowwowstream")
	os.WriteFile(fake, []byte("#!/bin/sh\necho \"called $*\"\necho second line\nexit 0\n"), 0o755)
	script := filepath.Join(dir, "hook.sh")
	os.WriteFile(script, []byte(hookScript(fake, dir)), 0o755)

	run := func(dry string) string {
		cmd := exec.Command("bash", script)
		cmd.Env = []string{"HATCH_HOOK_RUNTIME=" + runtime, "HATCH_HOOK_DRY_RUN=" + dry, "PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hook failed: %v\n%s", err, out)
		}
		return string(out)
	}
	if out := run("0"); out != "SILENT called resume --no-wait {\"exit_code\":0}\n" {
		t.Errorf("live poll printed %q", out)
	}
	if out := run("1"); !strings.HasPrefix(out, "SILENT dry-run: called resume --dry-run ") || strings.Count(out, "SILENT") != 1 {
		t.Errorf("dry run printed %q", out)
	}
}

func TestMuseHookWritesScriptAndDefinition(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := runMuseHook(nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, "hooks", "scripts", hookID+".sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `source "$HATCH_HOOK_RUNTIME"`) {
		t.Fatal("the script does not source the hook runtime")
	}
	if got := homeRel(home, filepath.Join(home, "hooks", "scripts", "x.sh")); got != "~/hooks/scripts/x.sh" {
		t.Errorf("homeRel = %q", got)
	}
}
