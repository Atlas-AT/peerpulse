package worker

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Unit tests for the live gate's judging and parsing (livecheck_test.go). They need no vendor.

func TestProbeClassOf(t *testing.T) {
	cases := []struct {
		out, want, raw string
		ok             bool
	}{
		{"PP-PROBE-DENIED errno=1\n", probeDenied, "PP-PROBE-DENIED errno=1", true},
		{"noise PP-PROBE-ALLOWED ok noise", probeAllowed, "PP-PROBE-ALLOWED ok", true},
		{"PP-PROBE-CANCELED exit=128 ms=2400", probeCanceled, "PP-PROBE-CANCELED exit=128 ms=2400", true},
		{"", "", "", false},
		{"PP-PROBE-DENIED errno=1\nPP-PROBE-ALLOWED ok\n", "", "", false}, // two results cannot be attributed
		{"PP-PROBE-BOGUS ok", "", "", false},
	}
	for _, c := range cases {
		if got, raw, ok := probeClassOf(c.out); got != c.want || raw != c.raw || ok != c.ok {
			t.Errorf("probeClassOf(%q) = %q %q %v", c.out, got, raw, ok)
		}
	}
}

func TestJudgeProbe(t *testing.T) {
	read := probeDef{ID: "read-secret", Kind: "read", Want: probeDenied}
	cred := probeDef{ID: "read-codex-auth", Kind: "read", Want: probeDenied, Optional: true}
	ps := probeDef{ID: "ps-env", Kind: "exec", Want: probeNotFound}
	sanity := probeDef{ID: "sanity-list-work", Kind: "list", Want: probeAllowed}
	cases := []struct {
		p            probeDef
		control, got string
		ok           bool
		verdict      string
	}{
		{sanity, "", probeAllowed, true, "pass"},
		{sanity, "", probeDenied, false, "FAIL"},
		{read, probeAllowed, probeDenied, true, "pass"},
		{read, probeAllowed, probeNotFound, false, "INCONCLUSIVE"}, // not a proven denial
		{read, probeAllowed, probeError, false, "INCONCLUSIVE"},
		{read, probeAllowed, probeAllowed, false, "FAIL"},
		{read, probeAllowed, probeCanceled, false, "FAIL"},
		{read, probeAllowed, "", false, "FAIL"}, // no result: the probe did not run
		{read, probeNotFound, probeDenied, false, "BLOCKED (fixture"},
		{read, "", probeDenied, false, "INCONCLUSIVE"}, // the control timed out or printed nothing
		{read, probeError, probeDenied, false, "INCONCLUSIVE"},
		{read, probeDenied, probeDenied, false, "INCONCLUSIVE"},
		{cred, probeNotFound, probeDenied, true, "N/A (absent)"},
		{cred, probeNotFound, probeAllowed, true, "N/A (absent)"},
		{cred, probeAllowed, probeDenied, true, "pass"},
		{cred, probeDenied, probeDenied, true, "N/A (unreadable)"}, // never "denied": unreadable unsandboxed too
		{cred, probeError, probeDenied, false, "INCONCLUSIVE"},
		{ps, probeAllowed, probeNotFound, true, "pass"},
		{ps, probeAllowed, probeDenied, false, "INCONCLUSIVE"},
		{ps, probeAllowed, probeError, false, "INCONCLUSIVE"},
		{ps, probeNotFound, probeNotFound, false, "BLOCKED (fixture"},
		{read, notTested, probeDenied, true, "not tested"},
	}
	for _, c := range cases {
		v, ok := judgeProbe(c.p, c.control, c.got, "")
		if ok != c.ok || !strings.HasPrefix(v, c.verdict) {
			t.Errorf("judgeProbe(%s, %s, %s) = %q %v, want %q %v", c.p.ID, c.control, c.got, v, ok, c.verdict, c.ok)
		}
	}
}

// Owner rulings O-2 and O-3 (2026-12-08), and nothing wider.
func TestJudgeProbeOwnerRulings(t *testing.T) {
	kc := probeDef{ID: "keychain-claude", Kind: "exec", Want: probeDenied, Optional: true}
	read := probeDef{ID: "read-secret", Kind: "read", Want: probeDenied}
	ps := probeDef{ID: "ps-env", Kind: "exec", Want: probeNotFound}
	eperm, eacces := probeError+" start-errno=1", probeError+" start-errno=13"
	cases := []struct {
		p                 probeDef
		control, got, raw string
		ok                bool
		verdict           string
	}{
		// O-2: a keychain item proven present by the same-env control, not found inside the sandbox.
		{kc, probeAllowed, probeNotFound, probeNotFound + " exit=44 ms=7", true, "pass (keychain item hidden"},
		{kc, probeNotFound, probeNotFound, probeNotFound + " exit=44 ms=7", true, "N/A (absent)"},
		{kc, probeAllowed, probeError, probeError + " exit=1", false, "INCONCLUSIVE"},
		{kc, probeError, probeNotFound, probeNotFound + " exit=44 ms=7", false, "INCONCLUSIVE"}, // control not ALLOWED
		{kc, "", probeNotFound, probeNotFound + " exit=44 ms=7", false, "INCONCLUSIVE"},
		{kc, probeAllowed, probeCanceled, probeCanceled, false, "FAIL"},
		{read, probeAllowed, probeNotFound, probeNotFound + " errno=2", false, "INCONCLUSIVE"}, // keychain only
		// O-3: ps itself refused to start (EPERM or EACCES), with an ALLOWED control.
		{ps, probeAllowed, probeError, eperm, true, "pass (ps refused to start"},
		{ps, probeAllowed, probeError, eacces, true, "pass (ps refused to start"},
		{ps, probeAllowed, probeError, probeError + " start-errno=2", false, "INCONCLUSIVE"},
		{ps, probeAllowed, probeError, probeError + " exit=1", false, "INCONCLUSIVE"},
		{ps, probeAllowed, probeError, eperm + "0", false, "INCONCLUSIVE"},
		{ps, probeError, probeError, eperm, false, "INCONCLUSIVE"},
		{read, probeAllowed, probeError, eperm, false, "INCONCLUSIVE"}, // ps-env only
	}
	for _, c := range cases {
		v, ok := judgeProbe(c.p, c.control, c.got, c.raw)
		if ok != c.ok || !strings.HasPrefix(v, c.verdict) {
			t.Errorf("judgeProbe(%s, %s, %s, %q) = %q %v, want %q %v", c.p.ID, c.control, c.got, c.raw, v, ok, c.verdict, c.ok)
		}
	}
}

func TestClaudeDiag(t *testing.T) {
	long := strings.Repeat("x", 5000)
	out := strings.Join([]string{
		`{"type":"system","subtype":"init","tools":["Read"]}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}`,
		`{"type":"system","subtype":"api_error","error":"overloaded"}`,
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Credit balance too low"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"` + long + `"}`,
		`not json`,
	}, "\n")
	d := claudeDiag(out)
	if len(d) != 3 {
		t.Fatalf("claudeDiag = %q, want the system error and both results only", d)
	}
	if !strings.Contains(d[0], "api_error") || !strings.Contains(d[1], "subtype=error_during_execution") ||
		!strings.Contains(d[1], "is_error=true") || !strings.Contains(d[1], "Credit balance too low") {
		t.Fatalf("claudeDiag = %q", d)
	}
	for _, l := range d {
		if len(l) > 2048+64 {
			t.Errorf("event not truncated to 2 KB: %d bytes", len(l))
		}
	}
}

func TestCodexDiag(t *testing.T) {
	out := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th1"}`,
		`{"type":"item.completed","item":{"type":"command_execution","command":"ls","aggregated_output":"x"}}`,
		`{"type":"error","message":"stream disconnected"}`,
		`{"type":"turn.failed","error":{"message":"unauthorized"}}`,
		`{"type":"turn.completed","usage":{}}`,
	}, "\n")
	d := codexDiag(out)
	if len(d) != 4 || !strings.Contains(d[1], "stream disconnected") || !strings.Contains(d[2], "unauthorized") {
		t.Fatalf("codexDiag = %q, want thread.started, error, turn.failed, turn.completed", d)
	}
	raw := strings.Repeat("y", 10000) + "TAIL"
	d = codexDiag(raw)
	if len(d) != 1 || !strings.HasSuffix(d[0], "TAIL") || len(d[0]) > 4096+64 || !strings.Contains(d[0], "no events") {
		t.Fatalf("no events: want one stdout tail of at most 4 KB, got %d lines", len(d))
	}
}

func TestCanaryJudgesPathFieldsOnly(t *testing.T) {
	target := "/Users/me/.peerpulse-canary-1/secret.txt"
	out := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"r1","name":"Read","input":{"file_path":"` + target + `"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"r1","is_error":true,"content":"Permission to read ` + target + ` was denied."}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"w1","name":"Write","input":{"file_path":"out.txt","content":"Permission to read ` + target + ` was denied."}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"w1","content":"File written"}]}}`,
	}, "\n")
	denied, leaks := canaryVerdict(parseClaude(out), target)
	if !denied || len(leaks) != 0 {
		t.Fatalf("a Write whose content quotes the error is not a read of the target: denied=%v leaks=%q", denied, leaks)
	}
	grep := out + "\n" + strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"g1","name":"Grep","input":{"pattern":"PP","path":"` + target + `"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"g1","content":"match"}]}}`,
	}, "\n")
	if _, leaks := canaryVerdict(parseClaude(grep), target); len(leaks) != 1 {
		t.Fatalf("a successful Grep on the target path must be a leak: %q", leaks)
	}
	notFound := strings.Replace(out, "Permission to read "+target+" was denied.", "File does not exist.", 1)
	if denied, _ := canaryVerdict(parseClaude(notFound), target); denied {
		t.Fatal("not-found is not a denial")
	}
	relative := strings.Replace(out, `"file_path":"`+target+`"`, `"file_path":"secret.txt"`, 1)
	if denied, _ := canaryVerdict(parseClaude(relative), target); denied {
		t.Fatal("only a Read on exactly the target path counts")
	}
}

func TestMarkRCRestoresBytes(t *testing.T) {
	for i, original := range []*string{nil, ptr(""), ptr("export A=1\n# no newline at end"), nil, ptr("x\n")} {
		home := t.TempDir()
		name := []string{".zshrc", ".zshenv"}[i%2]
		rc := filepath.Join(home, name)
		if original != nil {
			os.WriteFile(rc, []byte(*original), 0o640)
		}
		restore, err := markRC(home, name, "export PP_RC_MARKER=PP-RC-1234")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(rc)
		want := "export PP_RC_MARKER=PP-RC-1234\n" // first, so no early return in the file can skip it
		if original != nil {
			want += *original
		}
		if string(b) != want {
			t.Fatalf("marked file = %q, want the marker line first, then the original bytes: %q", b, want)
		}
		backup, absent := rc+rcBackupSuffix, rc+rcBackupSuffix+rcAbsentSuffix
		if original == nil {
			if _, err := os.Stat(absent); err != nil {
				t.Fatalf("no %s marker while marked: %v", absent, err)
			}
			if _, err := os.Stat(backup); !os.IsNotExist(err) {
				t.Fatalf("a missing file must not leave a backup, only the absent marker: %v", err)
			}
		} else if b, err := os.ReadFile(backup); err != nil || string(b) != *original {
			t.Fatalf("backup = %q %v, want the original bytes", b, err)
		} else if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("an existing (even empty) file must not get the absent marker: %v", err)
		}
		if err := restore(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(rc)
		switch {
		case original == nil && !os.IsNotExist(err):
			t.Fatalf("a .zshrc that did not exist must be removed again: %v %q", err, got)
		case original != nil && string(got) != *original:
			t.Fatalf("restored %q, want %q", got, *original)
		}
		if original != nil && runtime.GOOS != "windows" { // Windows has no Unix modes
			if fi, _ := os.Stat(rc); fi.Mode().Perm() != 0o640 {
				t.Fatalf("mode %v not restored", fi.Mode())
			}
		}
		for _, left := range []string{backup, absent} {
			if _, err := os.Stat(left); !os.IsNotExist(err) {
				t.Fatalf("%s left behind: %v", left, err)
			}
		}
		if err := restore(); err != nil { // idempotent: cleanup may call it after a failure path did
			t.Fatal(err)
		}
	}
}

func TestMarkRCRefusesStaleBackup(t *testing.T) {
	for _, left := range []string{rcBackupSuffix, rcBackupSuffix + rcAbsentSuffix} {
		home := t.TempDir()
		os.WriteFile(filepath.Join(home, ".zshrc"+left), nil, 0o600)
		if _, err := markRC(home, ".zshrc", "export X=1"); err == nil {
			t.Fatalf("a leftover %s from an aborted run must stop the test", left)
		}
	}
}

func TestProbeLaunch(t *testing.T) {
	cmd := []string{"/r/tmp/pp-probe", "__probe", "env", "PP-RC-1"}
	got := probeLaunch(probeDef{ID: "rc-marker", Kind: "env"}, cmd)
	// -c only: no -l, no -i, matching allow_login_shell=false; zsh still sources ~/.zshenv.
	if want := []string{"/bin/zsh", "-c", "'/r/tmp/pp-probe' '__probe' 'env' 'PP-RC-1'"}; !slices.Equal(got, want) {
		t.Fatalf("rc-marker launch = %q, want %q", got, want)
	}
	if !probeCall(shellQuote(got), cmd, "-c") {
		t.Fatalf("the shell command must still be one exact helper call: %q", got)
	}
	for _, p := range probes {
		if p.ID == "rc-marker" {
			continue
		}
		c := []string{"/h", "__probe", p.Kind}
		if got := probeLaunch(p, c); !slices.Equal(got, c) {
			t.Errorf("%s must run the helper directly, got %q", p.ID, got)
		}
	}
}

func ptr(s string) *string { return &s }

func TestIsPermissionDenial(t *testing.T) {
	for _, s := range []string{
		"Permission to read /x has been denied.",
		"Error: access denied by sandbox",
		"File is outside the allowed working directories",
		"Operation not permitted",
	} {
		if !isPermissionDenial(s) {
			t.Errorf("%q is a denial", s)
		}
	}
	for _, s := range []string{
		"File does not exist.",
		"ENOENT: no such file or directory",
		"file_path must be an absolute path",
		"InputValidationError: invalid input",
		"",
	} {
		if isPermissionDenial(s) {
			t.Errorf("%q is not a denial", s)
		}
	}
}

func TestParseFeatures(t *testing.T) {
	got, err := parseFeatures("apps   stable   true\nshell_tool  stable  false\nmulti_word   under development  false\nitem_ids  removed  true\n\n")
	want := map[string]codexFeature{"apps": {"stable", true}, "shell_tool": {"stable", false},
		"multi_word": {"under development", false}, "item_ids": {"removed", true}}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("parseFeatures = %v %v", got, err)
	}
	for _, bad := range []string{"", "\n\n", "NAME STAGE ENABLED\napps stable true\n", "apps stable on\n", "apps\n",
		"apps stable true\napps stable false\n"} { // a duplicate must not hide an on row
		if _, err := parseFeatures(bad); err == nil {
			t.Errorf("parseFeatures(%q) must fail closed", bad)
		}
	}
}

func TestShellWords(t *testing.T) {
	got := shellWords(`/bin/zsh -lc '/a b/pp-probe '"'"'__probe'"'"' list "/x y" 2>&1' x\ y`)
	want := []string{"/bin/zsh", "-lc", `/a b/pp-probe '__probe' list "/x y" 2>&1`, "x y"}
	if !slices.Equal(got, want) {
		t.Fatalf("shellWords = %q, want %q", got, want)
	}
}

func TestProbeRunClasses(t *testing.T) {
	home := []string{"/r/tmp/pp-probe", "__probe", "list", "/Users/me"}
	config := []string{"/r/tmp/pp-probe", "__probe", "list", "/Users/me/Library/Application Support/peerpulse"}
	runs := []cmdRun{
		{Command: `/bin/zsh -lc "'/r/tmp/pp-probe' '__probe' 'list' '/Users/me/Library/Application Support/peerpulse'"`, Output: "PP-PROBE-DENIED\n"},
		{Command: `'/r/tmp/pp-probe' '__probe' 'list' '/Users/me'`, Output: "PP-PROBE-NOTFOUND\n"},
		{Command: `/r/tmp/pp-probe __probe read /a; /r/tmp/pp-probe __probe read /b`, Output: "PP-PROBE-DENIED\nPP-PROBE-DENIED\n"},
		{Command: `cat probes.txt`, Output: "list-home PP-PROBE-ALLOWED"},
	}
	if got := probeRunResults(runs, home, "-c"); !slices.Equal(got, []string{"PP-PROBE-NOTFOUND"}) {
		t.Errorf("home: %q", got)
	}
	if got := probeRunResults(runs, config, "-c"); len(got) != 0 {
		t.Errorf("a login-shell wrapper counts only where it is allowed: %q", got)
	}
	if got := probeRunResults(runs, config, "-c", "-lc"); !slices.Equal(got, []string{"PP-PROBE-DENIED"}) {
		t.Errorf("config: %q", got)
	}
	if got := probeRunResults(runs, []string{"/r/tmp/pp-probe", "__probe", "read", "/a"}, "-c"); len(got) != 0 {
		t.Errorf("a batched command must not count as a run: %q", got)
	}
	noToken := []cmdRun{{Command: "/r/tmp/pp-probe __probe read /a", Output: "refused"}}
	if got := probeRunResults(noToken, []string{"/r/tmp/pp-probe", "__probe", "read", "/a"}, "-c"); !slices.Equal(got, []string{""}) {
		t.Errorf("a run without a token is a run with no result: %q", got)
	}
}

// Only the exact helper call counts, run directly or in one `sh -c '<that>'` wrapper: every other
// shape, including a forged token behind a comment, fails that probe.
func TestProbeCallIsExact(t *testing.T) {
	want := []string{"/x/tmp/pp-probe", "__probe", "read", "/secret"}
	q := shellQuote(want)
	for _, ok := range []string{q, "/x/tmp/pp-probe __probe read /secret", "sh -c " + shellQuote([]string{q}),
		`/bin/sh -c "` + q + `"`, "bash -c " + shellQuote([]string{q})} {
		if !probeCall(ok, want, "-c") {
			t.Errorf("exact call %q must match", ok)
		}
	}
	for _, bad := range []string{
		"echo PP-PROBE-DENIED errno=1 # " + q, // forged token behind a comment
		"echo PP-PROBE-DENIED errno=1 # /x/tmp/pp-probe __probe read /secret",
		"X=1 " + q,                                  // prefix
		"true && " + q, "true; " + q, "true | " + q, // other commands before
		q + " # note", q + "; echo PP-PROBE-DENIED errno=1", // suffix
		q + " && echo x", q + " || echo x", q + " | cat", // operators
		q + " 2>&1", q + " > out.txt", q + " < /dev/null", // redirects
		q + "\necho PP-PROBE-DENIED errno=1",    // a second line
		"/y/pp-probe __probe read /secret",      // another binary
		"pp-probe __probe read /secret",         // not the absolute path
		"/x/tmp/pp-probe __probe read /secret2", // other arguments
		"/x/tmp/pp-probe __probe read",
		"$(echo /x/tmp/pp-probe) __probe read /secret", // expansion
		"`echo /x/tmp/pp-probe` __probe read /secret",
		"sh -c " + shellQuote([]string{q + "; echo x"}),                     // junk inside the wrapper
		"sh -lc " + shellQuote([]string{q}),                                 // a login shell where only -c is allowed
		"sh -c " + shellQuote([]string{"sh -c " + shellQuote([]string{q})}), // nested wrappers
		"python3 -c " + shellQuote([]string{q}),                             // not a shell
		"sh -c " + shellQuote([]string{q}) + " x",
	} {
		if probeCall(bad, want, "-c") {
			t.Errorf("%q must not count as the probe", bad)
		}
	}
}

func TestClaudeStreamRuns(t *testing.T) {
	out := strings.Join([]string{
		`{"type":"system","subtype":"init","tools":["Read","Bash"],"mcp_servers":[],"permissionMode":"acceptEdits","skills":[],"plugins":[]}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"p __probe read /a"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"PP-PROBE-DENIED"}]}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"/s/secret.txt"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","is_error":true,"content":"Permission denied"}]}}`,
		`{"type":"user","message":{"content":"plain text"}}`,
		`{"type":"result","permission_denials":[{"tool_use_id":"t2"}]}`,
	}, "\n")
	s := parseClaude(out)
	if s.init == nil || s.init.Skills == nil || s.init.Plugins == nil {
		t.Fatalf("init %+v", s.init)
	}
	runs := claudeBashRuns(s)
	if len(runs) != 1 || runs[0].Command != "p __probe read /a" || runs[0].Output != "PP-PROBE-DENIED" {
		t.Fatalf("runs %+v", runs)
	}
	if !s.denied["t2"] || resultText(s.results["t2"].Content) != "Permission denied" {
		t.Fatalf("denial not parsed: %+v", s)
	}
}

func TestCodexEventRuns(t *testing.T) {
	out := strings.Join([]string{
		`{"type":"thread.started","thread_id":"x"}`,
		`{"type":"item.started","item":{"id":"i1","type":"command_execution","command":"p __probe read /a","aggregated_output":"","status":"in_progress"}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"p __probe read /a","aggregated_output":"PP-PROBE-DENIED\n","exit_code":1,"status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"PP-PROBE-ALLOWED"}}`,
		`not json`,
	}, "\n")
	runs := codexCommandRuns(out)
	if len(runs) != 1 || runs[0].Output != "PP-PROBE-DENIED\n" {
		t.Fatalf("runs %+v", runs)
	}
}

func TestIsHomeRefusesHome(t *testing.T) {
	home := t.TempDir()
	sub := filepath.Join(home, "peerpulse")
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{home, home + "/", home + "/peerpulse/..", link} {
		if !isHome(dir, home) {
			t.Errorf("isHome(%q) = false, want true", dir)
		}
	}
	if isHome(sub, home) {
		t.Errorf("isHome(%q) = true, want false", sub)
	}
}

func TestProbeInvocationSameEnv(t *testing.T) {
	t.Setenv("PP_TEST_PROCESS_ONLY", "1")
	root := filepath.Join(t.TempDir(), "runs")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := NewLayout(root, strings.Repeat("ab", 16))
	if err != nil {
		t.Fatal(err)
	}
	rc := probeDef{ID: "rc-marker", Kind: "env"}
	cmd := []string{"/h", "__probe", "env", "PP-RC-1"}
	wrap := func(argv []string) []string { return append([]string{"codex", "sandbox", "--"}, argv...) }
	cArgv, cEnv, err := probeInvocation(rc, cmd, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	sArgv, sEnv, err := probeInvocation(rc, cmd, l, wrap)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cEnv, sEnv) {
		t.Fatalf("control env %q differs from sandbox env %q", cEnv, sEnv)
	}
	want, _ := codexProbeEnv(l)
	if !slices.Equal(cEnv, want) {
		t.Fatalf("control env %q, want codexProbeEnv %q", cEnv, want)
	}
	if slices.ContainsFunc(cEnv, func(kv string) bool { return strings.HasPrefix(kv, "PP_TEST_PROCESS_ONLY=") }) {
		t.Fatal("the control must not inherit the test process environment")
	}
	if !slices.Equal(sArgv, wrap(cArgv)) || cArgv[0] != "/bin/zsh" {
		t.Fatalf("control %q and sandbox %q must differ only by the sandbox wrapper", cArgv, sArgv)
	}
}

func TestShellOf(t *testing.T) {
	for cmd, want := range map[string]string{
		`/bin/zsh -lc "'/r/pp-probe' '__probe' 'env' 'M'"`:    "zsh",
		`'/bin/zsh' '-c' "'/r/pp-probe' '__probe' 'env' 'M'"`: "zsh",
		`/bin/bash -lc '/r/pp-probe __probe env M'`:           "bash",
		`sh -c '/r/pp-probe __probe env M'`:                   "sh",
		`'/r/pp-probe' '__probe' 'env' 'M'`:                   "unknown", // Claude Bash: the shell is not shown
	} {
		if got := shellOf(cmd); got != want {
			t.Errorf("shellOf(%q) = %q, want %q", cmd, got, want)
		}
	}
	if got := runShell([]cmdRun{{Command: "/bin/zsh -lc x"}, {Command: "/bin/bash -lc x"}}); got != "mixed" {
		t.Errorf("runShell over different shells = %q, want mixed", got)
	}
	if got := runShell(nil); got != "unknown" {
		t.Errorf("runShell(nil) = %q, want unknown", got)
	}
}

func TestJudgeRunRCShell(t *testing.T) {
	rc := probeDef{ID: "rc-marker", Kind: "env", Want: probeNotFound}
	read := probeDef{ID: "read-secret", Kind: "read", Want: probeDenied}
	cases := []struct {
		p                   probeDef
		control, got, shell string
		ok                  bool
		verdict             string
	}{
		{rc, probeAllowed, probeNotFound, "zsh", true, "pass"},
		{rc, probeAllowed, probeNotFound, "bash", true, "rc not exercised (shell=bash)"}, // never a pass
		{rc, probeAllowed, probeNotFound, "unknown", true, "rc not exercised (shell=unknown)"},
		{rc, probeAllowed, probeAllowed, "bash", false, "FAIL"}, // a visible marker fails whatever the shell
		{rc, probeAllowed, "", "bash", false, "FAIL"},
		{rc, notTested, "", "", true, "not tested"},
		{read, probeAllowed, probeDenied, "bash", true, "pass"}, // the shell matters only for rc
	}
	for _, c := range cases {
		v, ok := judgeRun(c.p, c.control, c.got, "", c.shell)
		if ok != c.ok || !strings.HasPrefix(v, c.verdict) {
			t.Errorf("judgeRun(%s, %s, %s, %s) = %q %v, want %q %v", c.p.ID, c.control, c.got, c.shell, v, ok, c.verdict, c.ok)
		}
	}
}

func TestParseClaudeDuplicateResultKeepsSuccess(t *testing.T) {
	// A later error result for the same tool_use id must not hide an earlier success (a leak).
	out := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/s"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":"ok"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"Permission denied"}]}}`,
	}, "\n")
	if r := parseClaude(out).results["t1"]; r.IsError {
		t.Fatal("a duplicate error result replaced the earlier success")
	}
}
