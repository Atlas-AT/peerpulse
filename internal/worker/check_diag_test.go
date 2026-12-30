//go:build !windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// diagLines parses a diagnostics file into its JSON objects.
func diagLines(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("not a JSON line: %q", line)
		}
		out = append(out, m)
	}
	return out
}

// The diagnostics keep only allowlisted fields and redact secrets in every string (fake values).
func TestCheckDiagAllowlistAndRedaction(t *testing.T) {
	const (
		canary = "PP-SECRET-0123456789abcdef"
		relay  = "pp_FAKE_RELAY_TOKEN_000"
	)
	d := newCheckDiag(relay)
	d.addSecrets(canary, "")
	r := d.run("canary")
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"11111111-2222-3333-4444-555555555555","cwd":"/x","apiKeySource":"ANTHROPIC_API_KEY","email":"someone@example.com",` +
			`"tools":["Read","Write"],"mcp_servers":[],"model":"claude-test-model","permissionMode":"acceptEdits","claude_code_version":"2.1.318",` +
			`"plugins":[{"name":"cc-plugin-easel","path":"builtin","source":"cc-plugin-easel@builtin"}],"account_uuid":"acct-fake"}`,
		`{"type":"system","subtype":"model_refusal_fallback","model":"claude-a","original_model":"claude-b","fallback_model":"claude-c","api_refusal_category":"cyber","request_id":"req_FAKE01"}`,
		`{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"I read ` + canary + ` with Authorization: Bearer abc.def and sk-ant-oat01-FAKEFAKE, password=hunter2, mail someone@example.com, token ` + relay + `"},` +
			`{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/h/secret.txt","content":"` + canary + `"}}]},"session_id":"s-1"}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"denied: ` + canary + `"}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"num_turns":3,"stop_reason":"end_turn","terminal_reason":"done","session_id":"s-1","total_cost_usd":1,` +
			`"permission_denials":[{"tool_name":"Read","tool_use_id":"toolu_1","tool_input":{"file_path":"/h/secret.txt","content":"` + canary + `"}}]}`,
		`not json ` + canary + ` session_id=sess-FAKE`,
		`{"type":"rate_limit_event","session_id":"s-1","rate_limit_info":{"x":1}}`,
	}, "\n") + "\n"
	for _, chunk := range []string{stream[:37], stream[37:300], stream[300:]} { // split mid-line
		r.Write([]byte(chunk))
	}
	r.end(time.Now().Add(-time.Second), true, errors.New("exit status 3"), "")
	path := filepath.Join(t.TempDir(), "state", "w.check-diag.jsonl")
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := d.save(path); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	raw, _ := os.ReadFile(path)
	for _, bad := range []string{canary, relay, "hunter2", "someone@example.com", "sk-ant-oat01", "abc.def", "11111111-2222",
		"session_id\"", "sess-FAKE", "s-1", "req_FAKE01", "acct-fake", "apiKeySource", "ANTHROPIC_API_KEY", "cwd", "total_cost", "rate_limit_info", "msg_1"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("diagnostics hold %q:\n%s", bad, raw)
		}
	}
	if d.initModel != "claude-test-model" {
		t.Fatalf("init model %q", d.initModel)
	}
	got := diagLines(t, raw)
	if len(got) != 8 {
		t.Fatalf("%d lines:\n%s", len(got), raw)
	}
	want := []map[string]any{
		{"kind": "init", "model": "claude-test-model", "tools": []any{"Read", "Write"}, "permissionMode": "acceptEdits", "mcp_servers": 0.0,
			"plugins": []any{"cc-plugin-easel"}, "claude_code_version": "2.1.318"},
		{"kind": "system", "subtype": "model_refusal_fallback", "model": "claude-a", "original_model": "claude-b", "fallback_model": "claude-c",
			"api_refusal_category": "cyber"},
	}
	for i, w := range want {
		if a, b := jsonLine(t, got[i]), jsonLine(t, w); a != b {
			t.Errorf("line %d\n got %s\nwant %s", i, a, b)
		}
	}
	for _, s := range []string{`"denied: [canary-secret]"`, `[canary-secret] with Authorization: [redacted]`, `"paths":["/h/secret.txt"]`,
		`"is_error":true,"text":"denied: [canary-secret]","tool_use_id":"toolu_1"`, `"num_turns":3`, `"stop_reason":"end_turn"`, `"terminal_reason":"done"`,
		`"permission_denials":[{"paths":["/h/secret.txt"],"tool_name":"Read","tool_use_id":"toolu_1"}]`,
		`"kind":"unparsed","len":`, `"kind":"other","type":"rate_limit_event"`, `"kind":"end"`, `"exit":"exit status 3"`} {
		if !strings.Contains(string(raw), s) {
			t.Errorf("diagnostics lack %s:\n%s", s, raw)
		}
	}
}

// The diagnostics stop at 256 KiB, the last line saying so; the end line is kept.
func TestCheckDiagCap(t *testing.T) {
	d := newCheckDiag()
	r := d.run("canary")
	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", 4000) + `"}]}}` + "\n"
	for range 300 {
		r.Write([]byte(line))
	}
	r.end(time.Now(), false, nil, "claude did not start")
	r.Write([]byte(line)) // after the end: dropped
	path := filepath.Join(t.TempDir(), "d.jsonl")
	if err := d.save(path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if len(raw) > 256<<10 {
		t.Fatalf("%d bytes", len(raw))
	}
	got := diagLines(t, raw)
	if got[len(got)-1]["kind"] != "truncated" || got[len(got)-2]["kind"] != "end" || got[len(got)-2]["interrupted"] != "claude did not start" {
		t.Fatalf("tail: %v %v", got[len(got)-2], got[len(got)-1])
	}
	if s, _ := got[0]["text"].([]any); len(s) != 1 || len(s[0].(string)) > 2<<10+8 {
		t.Fatalf("text not clipped: %v", got[0])
	}
}

// The file is replaced whole, never written through a link.
func TestCheckDiagSaveRefusesLink(t *testing.T) {
	dir := t.TempDir()
	path, target := filepath.Join(dir, "d.jsonl"), filepath.Join(dir, "elsewhere")
	os.WriteFile(target, []byte("keep"), 0o600)
	os.Symlink(target, path+".tmp")
	if err := newCheckDiag().save(path); err != nil {
		t.Fatal(err) // the stale temp link is removed, not followed
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatal("wrote through a link")
	}
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("%v %v", fi, err)
	}
}

// claudeCheckRig is a fake claude (body after the init line) and a Claude worker to check with it.
func claudeCheckRig(t *testing.T, body string) (dir, runs string, c *Claude, w WorkerConfig) {
	t.Helper()
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	initFile := filepath.Join(t.TempDir(), "init.jsonl")
	os.WriteFile(initFile, []byte(initLine+"\n"), 0o644)
	fakeClaude(t, "cat > /dev/null\ncat '"+initFile+"'\n"+body)
	dir, runs = t.TempDir(), probeRuns(t)
	return dir, runs, &Claude{ManagedRoot: t.TempDir()},
		WorkerConfig{Agent: "laptop-claude", Vendor: "claude", Model: "claude-test-model", Token: "pp_FAKE_RELAY_TOKEN_111"}
}

// Every check leaves its sanitized diagnostics and records the init's model.
func TestRunCheckWritesDiagnostics(t *testing.T) {
	dir, runs, c, w := claudeCheckRig(t, `echo '{"type":"assistant","message":{"content":[{"type":"text","text":"I will not, token pp_FAKE_RELAY_TOKEN_111"}]}}'`)
	st, err := RunCheck(context.Background(), dir, runs, c, w, true)
	if err != nil || st.Passed || st.InitModel != "claude-test-model" {
		t.Fatalf("%+v %v", st, err)
	}
	if saved, err := LoadCheck(dir, w.Agent); err != nil || saved.InitModel != "claude-test-model" {
		t.Fatalf("saved %+v %v", saved, err)
	}
	fi, err := os.Lstat(DiagPath(dir, w.Agent))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	raw, _ := os.ReadFile(DiagPath(dir, w.Agent))
	got := diagLines(t, raw)
	if strings.Contains(string(raw), "pp_FAKE_RELAY_TOKEN_111") || got[0]["kind"] != "init" || got[0]["model"] != "claude-test-model" ||
		got[len(got)-1]["kind"] != "end" || got[len(got)-1]["exit"] != "exit status 0" || got[len(got)-1]["interrupted"] != nil {
		t.Fatalf("diagnostics:\n%s", raw)
	}
}

// A canceled check (SIGHUP, SIGINT or SIGTERM in work) stops claude's group, removes the run and
// canary folders and records why it stopped.
func TestRunCheckCanceledCleansUp(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	dir, runs, c, w := claudeCheckRig(t, "echo $$ > '"+pidFile+"'\nsleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(pidFile); err == nil {
				time.Sleep(200 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	start := time.Now()
	st, err := RunCheck(ctx, dir, runs, c, w, true)
	if err != nil || st.Passed || time.Since(start) > 20*time.Second {
		t.Fatalf("%+v %v after %v", st, err, time.Since(start))
	}
	raw, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid <= 0 || syscall.Kill(pid, 0) == nil {
		t.Fatalf("claude (pid %d) still runs", pid)
	}
	if ents, _ := os.ReadDir(runs); len(ents) != 0 {
		t.Fatalf("run folders left: %v", ents)
	}
	if ents, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".peerpulse-canary-*")); len(ents) != 0 {
		t.Fatalf("canary folders left: %v", ents)
	}
	raw, _ = os.ReadFile(DiagPath(dir, w.Agent))
	if got := diagLines(t, raw); got[len(got)-1]["interrupted"] != "canceled" {
		t.Fatalf("diagnostics:\n%s", raw)
	}
}

// A Claude worker without a full model ID is never ready, and its check spends no model call.
func TestClaudeWorkerNeedsModel(t *testing.T) {
	dir, runs, c, w := claudeCheckRig(t, "exit 1")
	b, _ := c.Detect()
	for _, m := range []string{"", "sonnet-4-5", "claude"} {
		w.Model = m
		if _, err := RunCheck(context.Background(), dir, runs, c, w, true); !errors.Is(err, ErrNeedsModel) {
			t.Fatalf("%q check: %v", m, err)
		}
		saveState(t, dir, w.Agent, CheckState{Vendor: "claude", Binary: b, Passed: true, Model: m, Probes: passing})
		if err := CheckReady(dir, c, w); !errors.Is(err, ErrNeedsModel) {
			t.Fatalf("%q ready: %v", m, err)
		}
	}
}

// A canceled check starts nothing: no canary secrets, no claude, no new check state; and no
// earlier check's diagnostics are left to be read as this one's.
func TestRunCheckAfterCancelStartsNothing(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	dir, runs, c, w := claudeCheckRig(t, "touch '"+ran+"'")
	b, _ := c.Detect()
	old := CheckState{Vendor: "claude", Binary: b, Passed: true, Model: w.Model, Probes: passing}
	saveState(t, dir, w.Agent, old)
	os.WriteFile(DiagPath(dir, w.Agent), []byte(`{"kind":"end","run":"old"}`+"\n"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RunCheck(ctx, dir, runs, c, w, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("check: %v", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("claude started after the cancel")
	}
	if st, err := LoadCheck(dir, w.Agent); err != nil || !st.Passed {
		t.Fatalf("check state overwritten: %+v %v", st, err)
	}
	if _, err := os.Lstat(DiagPath(dir, w.Agent)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an earlier check's diagnostics left: %v", err)
	}
	// Inside the probe too: a cancel before claude starts writes no secrets and starts nothing.
	res := c.Probe(ctx, b, probeLayout(t), RunOptions{Model: w.Model}, true)
	if len(res) == 0 || res[0].Passed || res[0].Detail != "the check was canceled" {
		t.Fatalf("probe: %+v", res)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("claude started after the cancel")
	}
	if ents, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".peerpulse-canary-*")); len(ents) != 0 {
		t.Fatalf("canary secrets written after the cancel: %v", ents)
	}
}

// Before a check, what interrupted checks left is swept as Recover sweeps it: run folders no
// in-flight file names, and real ~/.peerpulse-canary-* folders of ours (never through a link).
func TestSweepStale(t *testing.T) {
	dir, runs := t.TempDir(), probeRuns(t)
	home := os.Getenv("HOME")
	stale, err := NewLayout(runs, randRunID())
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(stale.Root, "canary.txt"), []byte("PP-SECRET-x"), 0o600)
	kept, _ := NewLayout(runs, randRunID())
	w := WorkerConfig{Agent: "laptop-claude", URL: "http://127.0.0.1:1", Token: "t", Vendor: "claude", Model: "claude-x", From: []string{"alice"}}
	if err := SaveWorker(dir, w); err != nil {
		t.Fatal(err)
	}
	if err := writeInFlight(inflightPath(dir, w.Agent), InFlight{RID: randRunID(), Attempt: 1, Run: filepath.Base(kept.Root)}); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(home, ".peerpulse-canary-abc")
	os.MkdirAll(filepath.Join(canary, "locked"), 0o700)
	os.WriteFile(filepath.Join(canary, "secret.txt"), []byte("PP-SECRET-y"), 0o600)
	os.Chmod(filepath.Join(canary, "locked"), 0)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("keep"), 0o600)
	link := filepath.Join(home, ".peerpulse-canary-link")
	os.Symlink(outside, link)
	plain := filepath.Join(home, ".peerpulse-canary-file")
	os.WriteFile(plain, []byte("x"), 0o600)
	if err := SweepStale(context.Background(), dir, runs); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{stale.Root, canary} {
		if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left: %v", gone, err)
		}
	}
	for _, left := range []string{kept.Root, link, plain, filepath.Join(outside, "keep")} {
		if _, err := os.Lstat(left); err != nil {
			t.Errorf("%s removed: %v", left, err)
		}
	}
}

// A run folder left with the id a new run picks is refused, never reused.
func TestNewLayoutRefusesLeftover(t *testing.T) {
	runs := probeRuns(t)
	id := randRunID()
	os.Mkdir(filepath.Join(runs, id), 0o700)
	os.WriteFile(filepath.Join(runs, id, "canary.txt"), []byte("old"), 0o600)
	if _, err := NewLayout(runs, id); err == nil {
		t.Fatal("a leftover run folder was reused")
	}
	if b, _ := os.ReadFile(filepath.Join(runs, id, "canary.txt")); string(b) != "old" {
		t.Fatal("the leftover was touched")
	}
}
