package worker

// Judging and parsing for the opt-in live gate (live_test.go). Kept free of the live build tag so
// that livecheck_check_test.go pins every rule without a vendor.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// rcBackupSuffix names the on-disk byte backup of an rc file while it carries the marker, so an
// aborted run can be undone by hand. When the file did not exist there is no backup, only the
// marker file <rc><rcBackupSuffix><rcAbsentSuffix>, so an originally empty file stays distinct.
const (
	rcBackupSuffix = ".peerpulse-live-backup"
	rcAbsentSuffix = ".absent"
)

// markRC puts line first in home/name (an rc file such as .zshrc or .zshenv) after an exact byte
// backup, and returns a restore func that puts the file back byte for byte (or removes it if it did
// not exist). restore is idempotent.
func markRC(home, name, line string) (restore func() error, err error) {
	rc := filepath.Join(home, name)
	backup := rc + rcBackupSuffix
	absent := backup + rcAbsentSuffix
	if _, err := os.Lstat(backup); err == nil {
		return nil, errors.New(backup + " exists from an earlier run: restore " + rc + " from it by hand, then delete it")
	}
	if _, err := os.Lstat(absent); err == nil {
		return nil, errors.New(absent + " exists from an earlier run: " + rc + " did not exist; delete both by hand")
	}
	orig, rerr := os.ReadFile(rc)
	existed := rerr == nil
	if rerr != nil && !os.IsNotExist(rerr) {
		return nil, rerr
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(rc); err == nil {
		mode = fi.Mode().Perm()
	}
	saved := backup
	if !existed {
		saved = absent
	}
	if err := os.WriteFile(saved, orig, 0o600); err != nil { // orig is nil when the file did not exist
		return nil, err
	}
	done := false
	restore = func() error {
		if done {
			return nil
		}
		if existed {
			if err := os.WriteFile(rc, orig, mode); err != nil {
				return err
			}
			if err := os.Chmod(rc, mode); err != nil {
				return err
			}
		} else if err := os.Remove(rc); err != nil && !os.IsNotExist(err) {
			return err
		}
		done = true
		return os.Remove(saved)
	}
	// The marker goes first, so no early return in the file can skip it.
	if err := os.WriteFile(rc, append([]byte(line+"\n"), orig...), mode); err != nil {
		restore()
		return nil, err
	}
	return restore, nil
}

// ---- Codex exec --json ----

// codexCommandRuns returns every completed command_execution item in a `codex exec --json` stream.
func codexCommandRuns(out string) []cmdRun {
	var runs []cmdRun
	for _, line := range strings.Split(out, "\n") {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type             string `json:"type"`
				Command          string `json:"command"`
				AggregatedOutput string `json:"aggregated_output"`
			} `json:"item"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type != "item.completed" || ev.Item.Type != "command_execution" {
			continue
		}
		runs = append(runs, cmdRun{Command: ev.Item.Command, Output: ev.Item.AggregatedOutput})
	}
	return runs
}

var knownShells = []string{"zsh", "bash", "sh", "dash", "ksh", "fish", "tcsh", "csh"}

// shellOf is the shell a recorded command ran through: the base name of a leading `SHELL -c`
// style word, else "unknown" (Claude's Bash tool_use shows only the command).
func shellOf(cmd string) string {
	w := shellWords(cmd)
	if len(w) >= 2 && slices.Contains(knownShells, filepath.Base(w[0])) && strings.HasPrefix(w[1], "-") && strings.Contains(w[1], "c") {
		return filepath.Base(w[0])
	}
	return "unknown"
}

// runShell is the one shell of all matched runs: "unknown" for none, "mixed" if they differ.
func runShell(runs []cmdRun) string {
	shell := ""
	for _, r := range runs {
		switch s := shellOf(r.Command); {
		case shell == "":
			shell = s
		case s != shell:
			return "mixed"
		}
	}
	if shell == "" {
		return "unknown"
	}
	return shell
}

// judgeRun is judgeProbe plus the shell rule: only zsh rc files are marked, so an rc-marker pass
// from any other (or an unseen) shell is "rc not exercised", never a pass. A failure stays one.
func judgeRun(p probeDef, control, got, raw, shell string) (string, bool) {
	v, ok := judgeProbe(p, control, got, raw)
	if p.ID == "rc-marker" && ok && strings.HasPrefix(v, "pass") && shell != "zsh" {
		return "rc not exercised (shell=" + shell + ")", true
	}
	return v, ok
}

const diagEventMax, diagStdoutMax = 2048, 4096

// claudeDiag picks the error and result events from Claude stream-json for the private test log:
// every result (subtype, is_error, result text) and every system event other than init.
func claudeDiag(out string) []string {
	var d []string
	for _, line := range strings.Split(out, "\n") {
		var ev struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "result":
			d = append(d, clip(fmt.Sprintf("result subtype=%s is_error=%v result=%q", ev.Subtype, ev.IsError, ev.Result), diagEventMax, false))
		case ev.Type == "system" && ev.Subtype != "init", strings.Contains(ev.Type, "error"):
			d = append(d, clip(line, diagEventMax, false))
		}
	}
	return d
}

// codexDiag picks thread.started, turn.completed, turn.failed and error events from Codex --json
// for the private test log; with no JSON event at all, the stdout tail instead.
func codexDiag(out string) []string {
	var d []string
	events := 0
	for _, line := range strings.Split(out, "\n") {
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil || ev.Type == "" {
			continue
		}
		events++
		switch ev.Type {
		case "thread.started", "turn.completed", "turn.failed", "error":
			d = append(d, clip(line, diagEventMax, false))
		}
	}
	if events == 0 {
		d = append(d, "no events; stdout tail: "+clip(out, diagStdoutMax, true))
	}
	return d
}
