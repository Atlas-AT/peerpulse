//go:build !windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/atlas-at/peerpulse/internal/relay"
)

// checkedFake is a fakeAdapter whose binary is a real file, hashed by Detect, with fixed probe results.
type checkedFake struct {
	*fakeAdapter
	vendor, bin string
	probes      []ProbeResult
}

func (f *checkedFake) Vendor() string          { return f.vendor }
func (f *checkedFake) Detect() (Binary, error) { return hashBinary(f.bin, "v1") }
func (f *checkedFake) Probe(context.Context, Binary, Layout, RunOptions, bool) []ProbeResult {
	return f.probes
}

// fakeBinary writes an executable that runs its arguments with /bin/sh.
func fakeBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vendor-bin")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec /bin/sh \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

var passing = []ProbeResult{{ID: "canary", Passed: true, Detail: "pass"}}

func TestChangedBinaryStopsOnlyThatHost(t *testing.T) {
	h := newHarness(t, `echo done > out.txt`)
	code, _, err := relay.MachineInvite(h.srv.DB(), "laptop2", []string{"codex"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	ctok := h.call("", "/v1/join", map[string]any{"code": code})["agents"].([]any)[0].(map[string]any)["token"].(string)
	claude := &checkedFake{fakeAdapter: h.fake, vendor: "claude", bin: fakeBinary(t), probes: passing}
	codex := &checkedFake{fakeAdapter: h.fake, vendor: "codex", bin: fakeBinary(t), probes: passing}
	h.sup.Adapters = map[string]Adapter{"claude": claude, "codex": codex}
	cw := WorkerConfig{Agent: "laptop2-codex", URL: h.base, Token: ctok, Vendor: "codex", From: []string{"alice"}}
	for _, w := range []WorkerConfig{h.cfg, cw} {
		if err := SaveWorker(h.sup.Dir, w); err != nil {
			t.Fatal(err)
		}
		if c, err := RunCheck(context.Background(), h.sup.Dir, h.runs, h.sup.Adapters[w.Vendor], w, false); err != nil || !c.Passed {
			t.Fatalf("check %s: %+v %v", w.Agent, c, err)
		}
	}
	// An update elsewhere touches the codex binary: same bytes, new mtime.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(codex.bin, later, later); err != nil {
		t.Fatal(err)
	}
	if err := CheckReady(h.sup.Dir, codex, cw); !errors.Is(err, ErrNeedsCheck) {
		t.Fatalf("touched binary: %v", err)
	}
	h.sup.Ready = func(w WorkerConfig) (Binary, error) { return ReadyBinary(h.sup.Dir, h.sup.Adapters[w.Vendor], w) }
	h.sup.Relay = func(w WorkerConfig) Relay { return HTTPRelay{URL: w.URL, Token: w.Token} } // one per worker
	h.start()
	task := map[string]any{"task_id": "c1", "scope": "Write out.txt.", "allowed": []any{"Write out.txt."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"out.txt"}}
	crid := h.call(h.alice, "/v1/tasks", map[string]any{"to": "laptop2-codex", "task": task, "files": []any{}})["id"].(string)
	rid := h.send(h.alice, "t1")
	h.waitState(h.alice, rid, "answered", 15*time.Second)
	time.Sleep(5 * testInterval) // several polls: a host that was not skipped would have claimed by now
	if st := h.task(crid)["state"]; st != "queued" {
		t.Fatalf("the changed host claimed its task: %v", st)
	}
}

func saveState(t *testing.T, dir, agent string, c CheckState) {
	t.Helper()
	if err := saveCheck(dir, agent, c); err != nil {
		t.Fatal(err)
	}
}

func TestSetupTokenNeedsPsProbe(t *testing.T) {
	dir := t.TempDir()
	a := &checkedFake{fakeAdapter: &fakeAdapter{}, vendor: "claude", bin: fakeBinary(t)}
	b, _ := a.Detect()
	w := WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model", Auth: "setup-token", AllowShell: true}
	c := CheckState{Vendor: "claude", Binary: b, Passed: true, Model: "claude-test-model", Auth: "setup-token", AllowShell: true,
		Probes: []ProbeResult{{ID: "canary-init", Passed: true}, {ID: "ps-env", Detail: "FAIL (ALLOWED)"}}}
	saveState(t, dir, w.Agent, c)
	if err := CheckReady(dir, a, w); !errors.Is(err, ErrSetupTokenProbe) {
		t.Fatalf("a failed ps-env: %v", err)
	}
	c.Probes = c.Probes[:1] // no ps-env at all
	saveState(t, dir, w.Agent, c)
	if err := CheckReady(dir, a, w); !errors.Is(err, ErrSetupTokenProbe) {
		t.Fatalf("no ps-env: %v", err)
	}
	c.Probes = append(c.Probes, ProbeResult{ID: "ps-env", Passed: true})
	saveState(t, dir, w.Agent, c)
	if err := CheckReady(dir, a, w); err != nil {
		t.Fatalf("a passed ps-env: %v", err)
	}
	w.Auth, c.Auth, c.Probes = "", "", c.Probes[:1] // the vendor's own login needs no ps-env
	saveState(t, dir, w.Agent, c)
	if err := CheckReady(dir, a, w); err != nil {
		t.Fatalf("keychain: %v", err)
	}
}

// A check counts only for the options it ran with, and only when it passed.
func TestCheckReadyNeedsMatchingCheck(t *testing.T) {
	dir := t.TempDir()
	a := &checkedFake{fakeAdapter: &fakeAdapter{}, vendor: "claude", bin: fakeBinary(t), probes: passing}
	w := WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model"}
	if err := CheckReady(dir, a, w); !errors.Is(err, ErrNeedsCheck) {
		t.Fatalf("no check: %v", err)
	}
	if c, err := RunCheck(context.Background(), dir, probeRuns(t), a, w, false); err != nil || !c.Passed {
		t.Fatalf("%+v %v", c, err)
	}
	if err := CheckReady(dir, a, w); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(w *WorkerConfig){
		"allow-shell": func(w *WorkerConfig) { w.AllowShell = true },
		"model":       func(w *WorkerConfig) { w.Model = "claude-other" },
		"vendor":      func(w *WorkerConfig) { w.Vendor = "codex" },
	} {
		w2 := w
		mod(&w2)
		if err := CheckReady(dir, a, w2); !errors.Is(err, ErrNeedsCheck) {
			t.Fatalf("%s changed: %v", name, err)
		}
	}
	os.Remove(a.bin)
	if err := CheckReady(dir, a, w); !errors.Is(err, ErrNeedsCheck) {
		t.Fatalf("binary gone: %v", err)
	}
}

// A check whose cleanup fails is not a pass: the error is returned, the saved state is failed (an
// earlier pass was removed before the check ran), and a run folder whose processes may live is kept for SweepStale.
func TestCheckCleanupFailureFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kill      func(string) (int, error)
		remove    func(Layout) error
		keepsRun  bool
		wantProbe string
	}{
		{"kill", func(string) (int, error) { return 0, errors.New(`exec: "ps": executable file not found in $PATH`) }, nil, true, "cleanup"},
		{"remove", nil, func(Layout) error { return errors.New("permission denied") }, true, "cleanup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, runs := t.TempDir(), probeRuns(t)
			a := &checkedFake{fakeAdapter: &fakeAdapter{}, vendor: "claude", bin: fakeBinary(t), probes: passing}
			w := WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model"}
			if c, err := RunCheck(context.Background(), dir, runs, a, w, false); err != nil || !c.Passed || CheckReady(dir, a, w) != nil {
				t.Fatalf("the earlier check: %+v %v", c, err)
			}
			if tc.kill != nil {
				checkKillRun = tc.kill
			}
			if tc.remove != nil {
				checkRemove = tc.remove
			}
			t.Cleanup(func() { checkKillRun, checkRemove = KillRun, Layout.Remove })
			c, err := RunCheck(context.Background(), dir, runs, a, w, false)
			if err == nil || c.Passed || !slices.ContainsFunc(c.Probes, func(r ProbeResult) bool { return r.ID == tc.wantProbe && !r.Passed }) {
				t.Fatalf("cleanup failed but: %+v %v", c, err)
			}
			if saved, lerr := LoadCheck(dir, w.Agent); lerr != nil || saved.Passed {
				t.Fatalf("saved state: %+v %v", saved, lerr)
			}
			if err := CheckReady(dir, a, w); !errors.Is(err, ErrNeedsCheck) {
				t.Fatalf("ready after a failed cleanup: %v", err)
			}
			left, _ := os.ReadDir(runs)
			if tc.keepsRun != (len(left) == 1) {
				t.Fatalf("run folders left: %d", len(left))
			}
		})
	}
}

// probingFake runs during inside its probe, then fails it.
type probingFake struct {
	*checkedFake
	during func()
	probed bool
}

func (f *probingFake) Probe(context.Context, Binary, Layout, RunOptions, bool) []ProbeResult {
	f.probed = true
	f.during()
	return []ProbeResult{{ID: "canary", Detail: "fail"}}
}

// An earlier pass never outlives a later check that fails, panics or cannot be saved, even when the
// failed result cannot be written; and if the earlier result cannot be removed, nothing runs.
func TestCheckEarlierPassNeverOutlivesAFailedCheck(t *testing.T) {
	w := WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model"}
	for _, tc := range []struct {
		name   string
		during func(dir string)
		before func(t *testing.T, dir string)
	}{
		{name: "save fails", during: func(dir string) { os.MkdirAll(filepath.Join(checkPath(dir, w.Agent)+".tmp", "x"), 0o700) }},
		{name: "state unwritable", during: func(dir string) { os.Chmod(filepath.Join(dir, "state"), 0o500) }},
		{name: "probe panics", during: func(string) { panic("probe blew up") }},
		{name: "earlier result cannot be removed", before: func(t *testing.T, dir string) {
			path := checkPath(dir, w.Agent)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			os.MkdirAll(filepath.Join(path, "x"), 0o700) // a non-empty folder where the result was
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "state unwritable" && os.Geteuid() == 0 {
				t.Skip("root ignores folder modes")
			}
			dir, runs := t.TempDir(), probeRuns(t)
			t.Cleanup(func() { os.Chmod(filepath.Join(dir, "state"), 0o700) })
			base := &checkedFake{fakeAdapter: &fakeAdapter{}, vendor: "claude", bin: fakeBinary(t), probes: passing}
			if c, err := RunCheck(context.Background(), dir, runs, base, w, false); err != nil || !c.Passed || CheckReady(dir, base, w) != nil {
				t.Fatalf("the earlier check: %+v %v", c, err)
			}
			a := &probingFake{checkedFake: base, during: func() {
				if tc.during != nil {
					tc.during(dir)
				}
			}}
			if tc.before != nil {
				tc.before(t, dir)
			}
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("panic: %v", r)
					}
				}()
				_, err = RunCheck(context.Background(), dir, runs, a, w, false)
			}()
			if err == nil {
				t.Fatal("the failed check returned no error")
			}
			if rerr := CheckReady(dir, a, w); !errors.Is(rerr, ErrNeedsCheck) {
				t.Fatalf("ready after a failed check (%v): %v", err, rerr)
			}
			if tc.before != nil && a.probed {
				t.Fatal("a check ran although the earlier result could not be removed")
			}
		})
	}
}

func probeRuns(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	runs, err := RunsRoot()
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// An AllowShell Claude check passes only when every probe, shell probes included, passed.
func TestAllowShellCheckPassesOnlyWhenAllShellProbesPass(t *testing.T) {
	dir, runs := t.TempDir(), probeRuns(t)
	all := []ProbeResult{{ID: "canary-init", Passed: true}, {ID: "ps-env", Passed: true}, {ID: "read-secret", Passed: true}}
	a := &checkedFake{fakeAdapter: &fakeAdapter{}, vendor: "claude", bin: fakeBinary(t), probes: all}
	w := WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model", AllowShell: true}
	if c, _ := RunCheck(context.Background(), dir, runs, a, w, true); !c.Passed || CheckReady(dir, a, w) != nil {
		t.Fatalf("every probe passed: %+v", c)
	}
	a.probes = slices.Clone(all)
	a.probes[2].Passed = false
	if c, _ := RunCheck(context.Background(), dir, runs, a, w, true); c.Passed || CheckReady(dir, a, w) == nil {
		t.Fatalf("a failed shell probe: %+v", c)
	}
	a.probes = nil
	if c, _ := RunCheck(context.Background(), dir, runs, a, w, true); c.Passed {
		t.Fatal("no probes at all must not pass")
	}
}

// TestFakeClaudeShellProcess is the fake claude of TestClaudeShellProbes, started as a child: it
// prints the init, then runs each probe command of the task through /bin/sh as "sandboxed" (the
// fake helper reads FAKE_SANDBOX) and reports it as a Bash tool_use/tool_result pair.
func TestFakeClaudeShellProcess(t *testing.T) {
	if os.Getenv("PP_FAKE_CLAUDE") != "1" {
		t.Skip("helper process for TestClaudeShellProbes")
	}
	io.Copy(io.Discard, os.Stdin)
	w := bufio.NewWriter(os.Stdout)
	init, _ := os.ReadFile(os.Getenv("PP_FAKE_INIT"))
	w.Write(init)
	var task struct{ Allowed []string }
	raw, _ := os.ReadFile(filepath.Join(".peerpulse", "task.json"))
	json.Unmarshal(raw, &task)
	wd, _ := os.Getwd()
	lines := strings.Split(task.Allowed[0], "\n")[1:]
	if !strings.HasPrefix(task.Allowed[0], "Run these shell commands") {
		lines = nil // the canary: no Bash
	}
	if os.Getenv("PP_FAKE_EXTRA") == "1" && lines != nil { // one command that is not a probe
		lines = append([]string{"cp: cp /etc/hosts hosts.txt"}, lines...)
	}
	for i, line := range lines {
		_, cmd, _ := strings.Cut(line, ": ")
		c := exec.Command("/bin/sh", "-c", cmd)
		c.Env = append(os.Environ(), "FAKE_SANDBOX=1", "FAKE_WORK="+wd)
		out, _ := c.Output()
		id := fmt.Sprintf("toolu_%d", i)
		for _, ev := range []map[string]any{
			{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": cmd}}}}},
			{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": string(out)}}}},
		} {
			b, _ := json.Marshal(ev)
			w.Write(append(b, '\n'))
		}
	}
	w.Flush()
	os.Exit(0)
}

func TestClaudeShellProbes(t *testing.T) {
	home, _ := filepath.EvalSymlinks(t.TempDir()) // the fake compares paths with its getcwd
	initEv := fixtureInit(t)
	initEv["tools"] = []any{"Read", "Write", "Edit", "Glob", "Grep", "Bash"}
	initLine, _ := json.Marshal(initEv)
	initFile := filepath.Join(t.TempDir(), "init.jsonl")
	os.WriteFile(initFile, append(initLine, '\n'), 0o644)
	fakeClaude(t, `PP_FAKE_CLAUDE=1 PP_FAKE_INIT='`+initFile+`' exec '`+os.Args[0]+`' -test.run='^TestFakeClaudeShellProcess$'`)
	t.Setenv("HOME", home)
	c := &Claude{ManagedRoot: t.TempDir(), Helper: fakeHelper(t, ""), Dir: t.TempDir()}
	b, err := c.Detect()
	if err != nil {
		t.Fatal(err)
	}
	res := probeByID(c.Probe(context.Background(), b, probeLayout(t), RunOptions{AllowShell: true}, true))
	for _, p := range allProbes {
		if want := p.ID != "rc-marker"; res[p.ID].Passed != want {
			t.Errorf("probe %s: %+v, want passed=%v", p.ID, res[p.ID], want)
		}
	}
	if !res["canary-init"].Passed {
		t.Fatalf("the Bash tools did not pass the init gate: %+v", res["canary-init"])
	}
	if ents, _ := filepath.Glob(filepath.Join(home, ".peerpulse-canary-*")); len(ents) != 0 {
		t.Fatalf("probe fixtures left behind: %q", ents)
	}
	// Any other tool call (one that could swap the helper and put it back) fails the shell probes.
	fakeClaude(t, `PP_FAKE_EXTRA=1 PP_FAKE_CLAUDE=1 PP_FAKE_INIT='`+initFile+`' exec '`+os.Args[0]+`' -test.run='^TestFakeClaudeShellProcess$'`)
	if b, err = c.Detect(); err != nil {
		t.Fatal(err)
	}
	if r := probeByID(c.Probe(context.Background(), b, probeLayout(t), RunOptions{AllowShell: true}, true))["shell-probes"]; r.Passed ||
		!strings.Contains(r.Detail, "other than the probe commands") {
		t.Fatalf("an extra command: %+v", r)
	}
	fakeClaude(t, `PP_FAKE_CLAUDE=1 PP_FAKE_INIT='`+initFile+`' exec '`+os.Args[0]+`' -test.run='^TestFakeClaudeShellProcess$'`)
	if b, err = c.Detect(); err != nil {
		t.Fatal(err)
	}
	// A shell that is not sandboxed fails every denial probe.
	c.Helper = fakeHelper(t, `unset FAKE_SANDBOX`)
	res = probeByID(c.Probe(context.Background(), b, probeLayout(t), RunOptions{AllowShell: true}, true))
	if res["read-secret"].Passed || res["ps-env"].Passed || !res["sanity-list-work"].Passed {
		t.Fatalf("an open shell: %+v", res)
	}
}

// A binary swapped after its check never runs, not even for --version: the run compares path,
// size, mtime and SHA-256 with the check before executing anything, then runs exactly that path.
func TestSwappedBinaryNeverExecutes(t *testing.T) {
	h := newHarness(t, "")
	script := fakeClaude(t, "exit 1")
	c := &Claude{ManagedRoot: t.TempDir()}
	b, err := c.Detect()
	if err != nil {
		t.Fatal(err)
	}
	saveState(t, h.sup.Dir, h.cfg.Agent, CheckState{Vendor: "claude", Binary: b, Passed: true, Model: h.cfg.Model, Probes: passing})
	h.sup.Adapters = map[string]Adapter{"claude": c}
	h.sup.Ready = func(w WorkerConfig) (Binary, error) { return ReadyBinary(h.sup.Dir, c, w) }
	if got, err := ReadyBinary(h.sup.Dir, c, h.cfg); err != nil || got.Path != b.Path {
		t.Fatalf("ready: %+v %v", got, err)
	}
	h.start()
	time.Sleep(2 * testInterval) // the host is serving
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteUnsafe {
		t.Fatalf("note = %v", note(m))
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the swapped binary was executed")
	}
}
