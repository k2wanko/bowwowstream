package main

// Muse has no systemd, and a replaced or restarted VM keeps only the home directory. What it does keep is the
// agent runtime's saved hooks: a script it polls every few seconds as plain shell, without the model, and starts
// polling again by itself after a reboot. "muse-hook" writes such a script, which runs "resume" on every poll, so
// the background stream is back within seconds of a restart or of the daemon dying.

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const hookID = "bowwowstream-resume"

func hookScript(bin, home string) string {
	q := strconv.Quote
	return `#!/usr/bin/env bash
# Written by "bowwowstream muse-hook". Muse polls it every few seconds and keeps it across reboots; it starts the
# background stream again whenever the stream is switched on and not running. "bowwowstream stop" switches the
# stream off, after which this does nothing.
source "$HATCH_HOOK_RUNTIME"
export HOME="${HOME:-` + strings.Trim(q(home), `"`) + `}"
export PATH="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin:${PATH:-}"
bin=` + q(bin) + `
if [ ! -x "$bin" ]; then
  silent "bowwowstream is not installed at $bin" '{}'
  exit 0
fi
if [ "${HATCH_HOOK_DRY_RUN:-0}" = "1" ]; then
  out=$("$bin" resume --dry-run 2>&1)
  out=${out%%$'\n'*}
  silent "dry-run: $out" '{"dry_run":true}'
  exit 0
fi
out=$("$bin" resume --no-wait 2>&1)
rc=$?
out=${out%%$'\n'*}
silent "$out" "{\"exit_code\":$rc}"
exit 0
`
}

type hookDefinition struct {
	Version          int    `json:"version"`
	ID               string `json:"id"`
	Enabled          bool   `json:"enabled"`
	ScriptPath       string `json:"script_path"`
	Prompt           string `json:"prompt"`
	PollIntervalSecs int    `json:"poll_interval_secs"`
	ScriptTimeout    int    `json:"script_timeout_secs"`
	Delivery         struct {
		Surface string `json:"surface"`
	} `json:"delivery"`
}

func runMuseHook(args []string) error {
	fs := flag.NewFlagSet("muse-hook", flag.ContinueOnError)
	dir := fs.String("dir", "", "where to write the script (default ~/hooks/scripts)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: bowwowstream muse-hook [--dir DIR]\n\n"+
			"Writes the script of a Muse hook that runs \"bowwowstream resume\" every 5 seconds, and prints the hook's\n"+
			"definition. The agent then registers the hook with Muse's runtime, dry-runs it and enables it.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if *dir == "" {
		*dir = filepath.Join(home, "hooks", "scripts")
	}
	bin := filepath.Join(home, ".local", "bin", "bowwowstream")
	if _, err := os.Stat(bin); err != nil {
		if exe, err := os.Executable(); err == nil {
			bin = exe
		}
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(*dir, hookID+".sh")
	if err := os.WriteFile(path, []byte(hookScript(bin, home)), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	def := hookDefinition{Version: 1, ID: hookID, Enabled: true, ScriptPath: homeRel(home, path), Prompt: "None.",
		PollIntervalSecs: 5, ScriptTimeout: 30}
	def.Delivery.Surface = "main"
	b, _ := json.MarshalIndent(def, "", "  ")
	fmt.Printf("wrote %s\n\nRegister this hook with Muse's runtime (it may start disabled), dry-run it, then enable it:\n%s\n", path, b)
	return nil
}

// homeRel writes path as ~/..., as Muse's hook definitions do, when it is under home.
func homeRel(home, path string) string {
	if r, err := filepath.Rel(home, path); err == nil && !strings.HasPrefix(r, "..") {
		return "~/" + r
	}
	return path
}
