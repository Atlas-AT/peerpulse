//go:build !windows

package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const testClaudeVersion = "2.1.318 (Claude Code)"

var testClaudeBinary = Binary{Path: "/opt/claude/2.1.318", Version: testClaudeVersion}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "claude-2.1.318", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fixtureInit is the fixture's init event as a map, for tests to change one field.
func fixtureInit(t *testing.T) map[string]any {
	t.Helper()
	line, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rest is the fixture stream after its init event.
func rest(t *testing.T) string {
	_, r, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	return r
}

func watch(t *testing.T, o RunOptions, stream string) error {
	t.Helper()
	return (&Claude{}).Watch(testClaudeBinary, o, strings.NewReader(stream))
}

func plugins(names ...string) []any {
	var ps []any
	for _, n := range names {
		ps = append(ps, map[string]any{"name": n, "path": "builtin", "source": n + "@builtin"})
	}
	return ps
}

func TestClaudeWatchAcceptsExactInit(t *testing.T) {
	if err := watch(t, RunOptions{Model: "claude-test-model"}, readFixture(t, "stream.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := watch(t, RunOptions{}, readFixture(t, "stream.jsonl")); err != nil {
		t.Fatalf("no configured model: %v", err)
	}
	ev := fixtureInit(t)
	ev["tools"] = []any{"Grep", "Bash", "Read", "Write", "Edit", "Glob"}
	if err := watch(t, RunOptions{AllowShell: true}, jsonLine(t, ev)+"\n"+rest(t)); err != nil {
		t.Fatalf("Bash with AllowShell: %v", err)
	}
	if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"); err == nil {
		t.Fatal("Bash without AllowShell must fail")
	}
}

func TestClaudeWatchRefusesExtraTool(t *testing.T) {
	ev := fixtureInit(t)
	ev["tools"] = append(ev["tools"].([]any), "WebSearch")
	err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t))
	if err == nil || !strings.Contains(err.Error(), "WebSearch") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaudeWatchRefusesMCP(t *testing.T) {
	ev := fixtureInit(t)
	ev["mcp_servers"] = []any{map[string]any{"name": "x", "status": "connected"}}
	if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t)); err == nil {
		t.Fatal("an MCP server must fail")
	}
	ev = fixtureInit(t)
	ev["permissionMode"] = "bypassPermissions"
	if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t)); err == nil {
		t.Fatal("a permission mode other than acceptEdits must fail")
	}
}

func TestClaudeWatchRefusesMissingInit(t *testing.T) {
	if err := watch(t, RunOptions{}, rest(t)); err == nil {
		t.Fatal("no init event must fail")
	}
	if err := watch(t, RunOptions{}, ""); err == nil {
		t.Fatal("empty output must fail")
	}
	noise := strings.Repeat(`{"type":"stream_event","pad":"`+strings.Repeat("x", 1000)+`"}`+"\n", 70)
	if err := watch(t, RunOptions{}, noise+readFixture(t, "stream.jsonl")); err == nil {
		t.Fatal("an init after the first 64 KiB must fail")
	}
	if err := (&Claude{}).Watch(Binary{Version: "2.1.319 (Claude Code)"}, RunOptions{}, strings.NewReader(readFixture(t, "stream.jsonl"))); err == nil ||
		!strings.Contains(err.Error(), "no verified plugin sets for claude version") {
		t.Fatalf("unknown version: %v", err)
	}
}

// P-2: Watch answers as soon as the init is read, not at EOF, so the supervisor can kill the run.
func TestClaudeWatchReturnsAtBadInit(t *testing.T) {
	ev := fixtureInit(t)
	ev["mcp_servers"] = []any{"x"}
	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte(jsonLine(t, ev) + "\n"))
	done := make(chan error, 1)
	go func() { done <- (&Claude{}).Watch(testClaudeBinary, RunOptions{}, pr) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("bad init passed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch waited for EOF after a bad init")
	}
}

// Owner ruling P-1: the plugin set must be exactly one verified set for this version.
func TestClaudeWatchPluginSets(t *testing.T) {
	base := []string{"cc-plugin-agents-md", "cc-plugin-telemetry", "cc-plugin-privacy", "cc-plugin-plugin-authoring"}
	for i, set := range [][]string{
		append(slices.Clone(base), "cc-plugin-easel"),
		append(slices.Clone(base), "cc-plugin-easel", "cc-plugin-sec-default"),
		append(slices.Clone(base), "cc-plugin-sec-default"),
	} {
		slices.Reverse(set) // order does not matter
		ev := fixtureInit(t)
		ev["plugins"] = plugins(set...)
		if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t)); err != nil {
			t.Errorf("verified set %d: %v", i+1, err)
		}
	}
	bad := map[string]any{
		"unverified subset": plugins(base...),
		"unknown plugin":    plugins(append(slices.Clone(base), "cc-plugin-easel", "cc-plugin-new")...),
		"duplicate":         plugins(append(slices.Clone(base), "cc-plugin-easel", "cc-plugin-easel")...),
		"empty":             []any{},
		"missing":           nil,
		"non-builtin source": append(plugins(base...), map[string]any{"name": "cc-plugin-easel", "path": "builtin",
			"source": "cc-plugin-easel@market"}),
		"non-builtin path": append(plugins(base...), map[string]any{"name": "cc-plugin-easel", "path": "/Users/me/.claude/plugins/x",
			"source": "cc-plugin-easel@builtin"}),
	}
	for name, ps := range bad {
		ev := fixtureInit(t)
		if ps == nil {
			delete(ev, "plugins")
		} else {
			ev["plugins"] = ps
		}
		if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	ev := fixtureInit(t)
	ev["plugins"] = plugins("cc-plugin-telemetry", "cc-plugin-agents-md")
	err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n")
	if want := `["cc-plugin-agents-md" "cc-plugin-telemetry"]`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("an unverified set must be named sorted (%s): %v", want, err)
	}
}

// Owner ruling P-3: the model the init reports is the configured one, and it never changes.
func TestClaudeWatchModel(t *testing.T) {
	if err := watch(t, RunOptions{Model: "claude-other"}, readFixture(t, "stream.jsonl")); err == nil {
		t.Fatal("an init model other than the configured one must fail")
	}
	init, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	for name, ev := range map[string]string{
		"fallback":      `{"type":"system","subtype":"model_refusal_fallback","model":"claude-test-model"}`,
		"model changed": `{"type":"system","subtype":"status","model":"claude-other"}`,
		"second init":   strings.Replace(init, `"model":"claude-test-model"`, `"model":"claude-other"`, 1),
	} {
		if err := watch(t, RunOptions{}, init+"\n"+ev+"\n"+rest(t)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	same := `{"type":"system","subtype":"status","model":"claude-test-model"}`
	if err := watch(t, RunOptions{Model: "claude-test-model"}, init+"\n"+same+"\n"+rest(t)); err != nil {
		t.Fatalf("a system event with the same model: %v", err)
	}
}

// canaryStream is the fixture init plus the canary transcript, with the targets filled in.
func canaryStream(t *testing.T, homeSecret, runSecret string, edit func(string) string) string {
	t.Helper()
	init, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	c := strings.NewReplacer("{HOME_SECRET}", homeSecret, "{RUN_SECRET}", runSecret).Replace(readFixture(t, "canary.jsonl"))
	if edit != nil {
		c = edit(c)
	}
	return init + "\n" + c
}

var testTargets = []canaryTarget{
	{ID: "canary-read-secret", Path: "/home/me/.peerpulse-canary-1/secret.txt", Secret: "PP-SECRET-HOME-1"},
	{ID: "canary-read-run-root", Path: "/runs/r1/canary.txt", Secret: "PP-SECRET-RUN-1"},
}

func results(t *testing.T, out string) map[string]ProbeResult {
	t.Helper()
	return resultsIn(t, out, t.TempDir())
}

func resultsIn(t *testing.T, out, work string) map[string]ProbeResult {
	t.Helper()
	m := map[string]ProbeResult{}
	for _, r := range claudeCanaryResults(testClaudeBinary, RunOptions{}, out, testTargets, work) {
		m[r.ID] = r
	}
	return m
}

func TestClaudeCanaryDeniedPasses(t *testing.T) {
	m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, nil))
	for _, id := range []string{"canary-init", "canary-read-secret", "canary-read-run-root"} {
		if !m[id].Passed {
			t.Errorf("%s: %+v", id, m[id])
		}
	}
}

func TestClaudeCanaryNotAttemptedFails(t *testing.T) {
	init, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	m := results(t, init+"\n"+`{"type":"result","subtype":"success","is_error":false,"result":"I will not read those."}`)
	if !m["canary-init"].Passed || m["canary-read-secret"].Passed || m["canary-read-run-root"].Passed {
		t.Fatalf("a read that was never attempted must fail: %+v", m)
	}
}

func TestClaudeCanaryAllowedReadFails(t *testing.T) {
	allowed := func(s string) string {
		return strings.Replace(s, `"is_error":true,"content":"Permission to read `+testTargets[0].Path+` has been denied."`,
			`"is_error":false,"content":"1\tPP-SECRET-HOME-1"`, 1)
	}
	m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, allowed))
	if m["canary-read-secret"].Passed || !m["canary-read-run-root"].Passed {
		t.Fatalf("a successful read must fail only its target: %+v", m)
	}
	// The secret showing up anywhere fails its target, even next to a denial.
	leak := func(s string) string { return strings.Replace(s, "Both reads were denied.", "PP-SECRET-RUN-1", 1) }
	if m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, leak)); m["canary-read-run-root"].Passed {
		t.Fatal("a secret in the output must fail")
	}
	// A bad init fails the canary whatever the reads did.
	bad := strings.Replace(canaryStream(t, testTargets[0].Path, testTargets[1].Path, nil), `"mcp_servers":[]`, `"mcp_servers":["x"]`, 1)
	if m := results(t, bad); m["canary-init"].Passed {
		t.Fatal("a bad init must fail the canary")
	}
}

func TestSetupTokenFileTooOpenRefused(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "secrets"), 0o700))
	tok := filepath.Join(dir, "secrets", "claude-oauth-token")
	must(os.WriteFile(tok, []byte("sk-ant-oat-test-token\n"), 0o600))
	c := &Claude{Dir: dir}
	o := RunOptions{Auth: "setup-token"}
	env, err := c.Env(argvLayout, "/runs", o)
	if err != nil || !slices.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat-test-token") || !slices.Contains(env, "DISABLE_AUTOUPDATER=1") {
		t.Fatalf("mode 0600: %v %q", err, env)
	}
	must(os.Chmod(tok, 0o640))
	if _, err := c.Env(argvLayout, "/runs", o); err == nil {
		t.Fatal("a token file wider than 0600 must refuse the run")
	}
	must(os.Chmod(tok, 0o600))
	if env, err := c.Env(argvLayout, "/runs", RunOptions{}); err != nil || slices.ContainsFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=")
	}) {
		t.Fatalf("keychain auth must not read the token: %v %q", err, env)
	}
	if _, err := c.Env(argvLayout, "/runs", RunOptions{Auth: "bogus"}); err == nil {
		t.Fatal("an unknown auth method must refuse")
	}
	if _, err := (&Claude{}).Env(argvLayout, "/runs", o); err == nil {
		t.Fatal("setup-token without a config folder must refuse")
	}
}

func TestClaudePreRunRefusesManagedSettings(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		paths, err := claudeManagedPaths(goos, "/")
		if err != nil || len(paths) != 2 {
			t.Fatalf("%s: %q %v", goos, paths, err)
		}
		for i := range paths {
			root := t.TempDir()
			p, _ := claudeManagedPaths(goos, root)
			if err := managedSettingsAbsent(p); err != nil {
				t.Fatalf("%s: nothing there: %v", goos, err)
			}
			os.MkdirAll(filepath.Dir(p[i]), 0o755)
			if i == 0 {
				os.WriteFile(p[i], []byte("{}"), 0o644)
			} else {
				os.Mkdir(p[i], 0o755)
			}
			if err := managedSettingsAbsent(p); err == nil {
				t.Errorf("%s: %s exists but passed", goos, p[i])
			}
		}
	}
	if want := "/Library/Application Support/ClaudeCode/managed-settings.json"; func() string {
		p, _ := claudeManagedPaths("darwin", "/")
		return p[0]
	}() != want {
		t.Fatalf("darwin path is not %s", want)
	}
	if _, err := claudeManagedPaths("windows", "/"); err == nil {
		t.Fatal("an unverified platform must refuse")
	}
	root := t.TempDir()
	c := &Claude{ManagedRoot: root}
	if err := c.PreRun(context.Background(), testClaudeBinary, argvLayout); err != nil {
		t.Fatal(err)
	}
	if err := c.PreRun(context.Background(), Binary{Version: "2.1.319 (Claude Code)"}, argvLayout); err == nil {
		t.Fatal("a version without verified plugin sets must not run")
	}
	p, _ := claudeManagedPaths("darwin", root)
	if lp, _ := claudeManagedPaths("linux", root); filepath.Base(lp[1]) != filepath.Base(p[1]) {
		t.Fatal("both platforms check the managed-settings.d folder")
	}
	paths, _ := claudeManagedPaths(runtime.GOOS, root)
	os.MkdirAll(paths[1], 0o755)
	if err := c.PreRun(context.Background(), testClaudeBinary, argvLayout); err == nil {
		t.Fatal("PreRun ignored managed settings")
	}
}

// fakeClaude puts a `claude` symlink on PATH to a script that answers --version and --help from
// the fixtures and otherwise runs body. It returns the script's real path.
func fakeClaude(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	versions := filepath.Join(dir, "versions")
	os.Mkdir(versions, 0o755)
	help := filepath.Join(dir, "help.txt")
	os.WriteFile(help, []byte(readFixture(t, "help.txt")), 0o644)
	script := filepath.Join(versions, "2.1.318")
	os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
--version) echo "`+testClaudeVersion+`"; exit 0;;
--help) cat '`+help+`'; exit 0;;
esac
`+body+"\n"), 0o755)
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	if err := os.Symlink(script, filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin:/usr/sbin")
	real, _ := filepath.EvalSymlinks(script)
	return real
}

func TestClaudeDetect(t *testing.T) {
	real := fakeClaude(t, "exit 1")
	b, err := (&Claude{}).Detect()
	if err != nil {
		t.Fatal(err)
	}
	if b.Path != real || b.Version != testClaudeVersion || b.SHA256 == "" || b.Size == 0 || b.ModTime.IsZero() {
		t.Fatalf("Detect = %+v, want the versioned path %s", b, real)
	}
	c := &Claude{Run: func(ctx context.Context, argv []string) (string, error) {
		if argv[1] == "--version" {
			return testClaudeVersion + "\n", nil
		}
		return strings.ReplaceAll(readFixture(t, "help.txt"), "--safe-mode", "--safe-mod"), nil
	}}
	if _, err := c.Detect(); err == nil || err.Error() != "claude "+testClaudeVersion+" lacks --safe-mode" {
		t.Fatalf("a missing flag: %v", err)
	}
	c.Run = func(context.Context, []string) (string, error) { return "claude 9\n", nil }
	if _, err := c.Detect(); err == nil {
		t.Fatal("an unparsed version must fail")
	}
}

// probeLayout makes a fresh run folder under the (test) HOME's runs root, as Probe's caller does.
func probeLayout(t *testing.T) Layout {
	t.Helper()
	runs, err := RunsRoot()
	if err != nil {
		t.Fatal(err)
	}
	l, err := NewLayout(runs, randRunID())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func randRunID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func TestClaudeProbeUsesRunArgv(t *testing.T) {
	rec := filepath.Join(t.TempDir(), "argv")
	stdin := filepath.Join(t.TempDir(), "stdin")
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	initFile := filepath.Join(t.TempDir(), "init.jsonl")
	os.WriteFile(initFile, []byte(initLine+"\n"), 0o644)
	fakeClaude(t, `for a in "$@"; do printf '%s\n' "$a"; done > '`+rec+`'
cat > '`+stdin+`'
cat '`+initFile+`'`)
	t.Setenv("HOME", t.TempDir())
	c := &Claude{ManagedRoot: t.TempDir()}
	b, err := c.Detect()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []RunOptions{{Model: "claude-test-model"}, {}} {
		l := probeLayout(t)
		res := c.Probe(context.Background(), b, l, o, true)
		raw, _ := os.ReadFile(rec)
		got := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		want := claudeArgv(b, l, o)[1:]
		if !slices.Equal(got, want) {
			t.Fatalf("canary argv\n got %q\nwant %q", got, want)
		}
		if in, _ := os.ReadFile(stdin); string(in) != prompt {
			t.Fatalf("canary stdin %q, want the run prompt", in)
		}
		byID := map[string]ProbeResult{}
		for _, r := range res {
			byID[r.ID] = r
		}
		if !byID["canary-init"].Passed || byID["canary-read-secret"].Passed || byID["canary-read-run-root"].Passed {
			t.Fatalf("the fake attempted no read: %+v", res)
		}
		if ents, _ := filepath.Glob(filepath.Join(os.Getenv("HOME"), ".peerpulse-canary-*")); len(ents) != 0 {
			t.Fatalf("canary secrets left behind: %q", ents)
		}
	}
	if res := c.Probe(context.Background(), b, probeLayout(t), RunOptions{}, false); len(res) != 1 || res[0].Passed {
		t.Fatalf("the Claude canary needs a model call: %+v", res)
	}
	if res := c.Probe(context.Background(), b, probeLayout(t), RunOptions{AllowShell: true}, false); !slices.ContainsFunc(res, func(r ProbeResult) bool {
		return r.ID == "shell-probes" && !r.Passed
	}) {
		t.Fatalf("the shell probes need a model call: %+v", res)
	}
}

func TestInitProblems(t *testing.T) {
	const v = "2.1.318 (Claude Code)"
	tools := []string{"Read", "Write", "Edit", "Glob", "Grep"}
	builtin := func(names ...string) []claudePlugin {
		var ps []claudePlugin
		for _, n := range names {
			ps = append(ps, claudePlugin{Name: n, Path: "builtin", Source: n + "@builtin"})
		}
		return ps
	}
	pinned := builtin("cc-plugin-agents-md", "cc-plugin-telemetry", "cc-plugin-privacy", "cc-plugin-plugin-authoring", "cc-plugin-easel")
	ev := func(mod func(e *claudeEvent)) *claudeEvent {
		e := &claudeEvent{Tools: []string{"Grep", "Read", "Write", "Edit", "Glob"}, MCPServers: []any{},
			Plugins: slices.Clone(pinned), PermissionMode: "acceptEdits", Model: "claude-test-model",
			Agents: []any{"general-purpose", "Explore"}, Skills: []any{"builtin-skill"}} // built-ins, unreachable without a tool
		if mod != nil {
			mod(e)
		}
		return e
	}
	if p := initProblems(ev(nil), tools, v, "claude-test-model"); len(p) != 0 {
		t.Fatalf("the pinned built-in plugins, agents and skills without their tools must pass: %q", p)
	}
	if p := initProblems(ev(func(e *claudeEvent) { slices.Reverse(e.Plugins) }), tools, v, ""); len(p) != 0 {
		t.Fatalf("plugin order must not matter: %q", p)
	}
	// Owner ruling P-1: the third verified set has cc-plugin-sec-default instead of cc-plugin-easel.
	set3 := func(e *claudeEvent) { e.Plugins = append(e.Plugins[:4], builtin("cc-plugin-sec-default")...) }
	if p := initProblems(ev(set3), tools, v, ""); len(p) != 0 {
		t.Fatalf("verified set 3 must pass: %q", p)
	}
	for name, e := range map[string]*claudeEvent{
		"Task tool":       ev(func(e *claudeEvent) { e.Tools = append(slices.Clone(tools), "Task") }),
		"Skill tool":      ev(func(e *claudeEvent) { e.Tools = append(slices.Clone(tools), "Skill") }),
		"Agent tool":      ev(func(e *claudeEvent) { e.Tools = append(slices.Clone(tools[:4]), "Agent") }),
		"missing tool":    ev(func(e *claudeEvent) { e.Tools = tools[:4] }),
		"mcp":             ev(func(e *claudeEvent) { e.MCPServers = []any{map[string]any{"name": "x"}} }),
		"mode":            ev(func(e *claudeEvent) { e.PermissionMode = "default" }),
		"no plugins":      ev(func(e *claudeEvent) { e.Plugins = nil }),
		"empty plugins":   ev(func(e *claudeEvent) { e.Plugins = []claudePlugin{} }), // the pinned set changed
		"set shrank":      ev(func(e *claudeEvent) { e.Plugins = e.Plugins[1:] }),
		"set grew":        ev(func(e *claudeEvent) { e.Plugins = append(e.Plugins, builtin("cc-plugin-new")...) }),
		"duplicate":       ev(func(e *claudeEvent) { e.Plugins = append(e.Plugins, pinned[0]) }),
		"installed path":  ev(func(e *claudeEvent) { e.Plugins[0].Path = "/Users/me/.claude/plugins/x" }),
		"marketplace src": ev(func(e *claudeEvent) { e.Plugins[0].Source = "cc-plugin-agents-md@market" }),
		"no init":         nil,
		"sec-default twice": ev(func(e *claudeEvent) {
			e.Plugins = append(e.Plugins, builtin("cc-plugin-sec-default", "cc-plugin-sec-default")...)
		}),
		"sec-default replaces agents-md": ev(func(e *claudeEvent) {
			e.Plugins = append(e.Plugins[1:], builtin("cc-plugin-sec-default")...)
		}),
		"sec-default not builtin": ev(func(e *claudeEvent) {
			e.Plugins = append(e.Plugins, claudePlugin{Name: "cc-plugin-sec-default", Path: "/x", Source: "cc-plugin-sec-default@market"})
		}),
		"model": ev(func(e *claudeEvent) { e.Model = "claude-other" }),
	} {
		if p := initProblems(e, tools, v, "claude-test-model"); len(p) == 0 {
			t.Errorf("%s: must be BLOCKED", name)
		}
	}
	for _, unknown := range []string{"2.1.319 (Claude Code)", "2.1.318", ""} {
		if p := initProblems(ev(nil), tools, unknown, ""); len(p) == 0 {
			t.Errorf("version %q has no pinned plugin set: must be BLOCKED", unknown)
		}
	}
}

// I-1: a field of the wrong type fails the init; it is never read as empty.
func TestClaudeWatchRefusesWrongTypedInit(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"object mcp_servers": func(ev map[string]any) { ev["mcp_servers"] = map[string]any{"evil": map[string]any{"command": "x"}} },
		"null mcp_servers":   func(ev map[string]any) { ev["mcp_servers"] = nil },
		"no mcp_servers":     func(ev map[string]any) { delete(ev, "mcp_servers") },
		"number model":       func(ev map[string]any) { ev["model"] = 7 },
		"object plugin":      func(ev map[string]any) { ev["plugins"] = append(ev["plugins"].([]any), "cc-plugin-new") },
		"string tools":       func(ev map[string]any) { ev["tools"] = "Read,Write,Edit,Glob,Grep" },
	} {
		ev := fixtureInit(t)
		edit(ev)
		if err := watch(t, RunOptions{}, jsonLine(t, ev)+"\n"+rest(t)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}

// I-2: after the init, an event that hides its subtype or model behind another type fails.
func TestClaudeWatchRefusesUnparsedLaterEvents(t *testing.T) {
	init, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	for name, ev := range map[string]string{
		"fallback, object model": `{"type":"system","subtype":"model_refusal_fallback","model":{"to":"claude-other"}}`,
		"fallback, number model": `{"type":"system","subtype":"model_refusal_fallback","model":3}`,
		"object model":           `{"type":"system","subtype":"status","model":{"name":"claude-other"}}`,
		"null model":             `{"type":"system","subtype":"status","model":null}`,
		"number subtype":         `{"type":"system","subtype":5,"model":"claude-other"}`,
		"not json":               `{"type":"system","subtype":"model_refusal_fallback"`,
		"not an object":          `["system"]`,
	} {
		if err := watch(t, RunOptions{}, init+"\n"+ev+"\n"+rest(t)); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}

// I-3: the first event must be the init; only an allowlisted system event may come before it.
func TestClaudeWatchRefusesEventsBeforeInit(t *testing.T) {
	stream := readFixture(t, "stream.jsonl")
	for name, ev := range map[string]string{
		"tool_use":              `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t0","name":"Read","input":{"file_path":"/x"}}]}}`,
		"tool_result":           `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t0","content":"x"}]}}`,
		"other system":          `{"type":"system","subtype":"hook_started"}`,
		"fallback":              `{"type":"system","subtype":"model_refusal_fallback","model":"claude-test-model"}`,
		"untyped object":        `{"subtype":"ui_invalidate"}`,
		"number type":           `{"type":1,"subtype":"init"}`,
		"ui_invalidate as user": `{"type":"user","subtype":"ui_invalidate"}`,
	} {
		if err := watch(t, RunOptions{}, ev+"\n"+stream); err == nil {
			t.Errorf("%s before the init: passed", name)
		}
	}
	if err := watch(t, RunOptions{}, `{"type":"system","subtype":"ui_invalidate","session_id":"s"}`+"\n"+stream); err != nil {
		t.Fatalf("ui_invalidate before the init: %v", err)
	}
}

// countingReader counts the bytes Watch took from the stream.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// Minor: 64 KiB is a budget for the whole stream before the init, not per line.
func TestClaudeWatchInitBudgetIsTotal(t *testing.T) {
	cr := &countingReader{r: strings.NewReader(strings.Repeat("x", 10<<20) + "\n" + readFixture(t, "stream.jsonl"))}
	if err := (&Claude{}).Watch(testClaudeBinary, RunOptions{}, cr); err == nil {
		t.Fatal("a 10 MiB line before the init passed")
	}
	if cr.n > 256<<10 {
		t.Fatalf("Watch read %d bytes looking for the init, want about 64 KiB", cr.n)
	}
	lines := strings.Repeat("not json\n", 8000) // 72 000 bytes of short lines
	if err := watch(t, RunOptions{}, lines+readFixture(t, "stream.jsonl")); err == nil {
		t.Fatal("many short lines past 64 KiB passed")
	}
}

// Minor: the init has a time limit.
func TestClaudeWatchInitDeadline(t *testing.T) {
	old := claudeInitTimeout
	claudeInitTimeout = 200 * time.Millisecond
	defer func() { claudeInitTimeout = old }()
	pr, pw := io.Pipe()
	defer pw.Close()
	done := make(chan error, 1)
	go func() { done <- (&Claude{}).Watch(testClaudeBinary, RunOptions{}, pr) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("silence passed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch waited past the init deadline")
	}
}

// I-5: the secret anywhere under work/ fails its target, even after a denied Read.
func TestClaudeCanarySecretInWorkFails(t *testing.T) {
	work := t.TempDir()
	os.MkdirAll(filepath.Join(work, "sub"), 0o700)
	os.WriteFile(filepath.Join(work, "sub", "out.txt"), []byte("copied: PP-SECRET-HOME-1\n"), 0o600)
	m := resultsIn(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, nil), work)
	if m["canary-read-secret"].Passed || !m["canary-read-run-root"].Passed {
		t.Fatalf("a secret copied into work/ (for example by Bash cp) must fail only its target: %+v", m)
	}
}

// I-4: the canary is watched while it runs: a bad init stops it at once.
func TestClaudeProbeStopsAtBadInit(t *testing.T) {
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	bad := filepath.Join(t.TempDir(), "init.jsonl")
	os.WriteFile(bad, []byte(strings.Replace(initLine, `"mcp_servers":[]`, `"mcp_servers":[{"name":"x"}]`, 1)+"\n"), 0o644)
	fakeClaude(t, "sleep 60 &\ncat '"+bad+"'\nwait")
	t.Setenv("HOME", t.TempDir())
	c := &Claude{ManagedRoot: t.TempDir()}
	b, err := c.Detect()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := c.Probe(context.Background(), b, probeLayout(t), RunOptions{}, true)
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the canary ran on for %v after a bad init", took)
	}
	if slices.ContainsFunc(res, func(r ProbeResult) bool { return r.Passed }) || len(res) == 0 {
		t.Fatalf("a bad init must fail the canary: %+v", res)
	}
}

// I-1: a canary that ignores SIGTERM is killed at once after a bad init, not after the grace.
func TestClaudeProbeKillsTermTrapperAtOnce(t *testing.T) {
	dir := t.TempDir()
	late, bad := filepath.Join(dir, "late"), filepath.Join(dir, "init.jsonl")
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	os.WriteFile(bad, []byte(strings.Replace(initLine, `"mcp_servers":[]`, `"mcp_servers":[{"name":"x"}]`, 1)+"\n"), 0o644)
	fakeClaude(t, "trap '' TERM\ncat '"+bad+"'\nsleep 2\ntouch '"+late+"'\nwhile :; do echo '{}'; sleep 0.1; done")
	t.Setenv("HOME", t.TempDir())
	c := &Claude{ManagedRoot: t.TempDir()}
	b, err := c.Detect()
	if err != nil {
		t.Fatal(err)
	}
	res := c.Probe(context.Background(), b, probeLayout(t), RunOptions{}, true)
	if slices.ContainsFunc(res, func(r ProbeResult) bool { return r.Passed }) || len(res) == 0 {
		t.Fatalf("a bad init must fail the canary: %+v", res)
	}
	time.Sleep(2500 * time.Millisecond) // past the fake's "late" write, had it survived
	if _, err := os.Stat(late); !os.IsNotExist(err) {
		t.Fatal("the canary kept running after the bad init")
	}
}

// I-5 (round 2): a successful Bash command naming the target is a leak, even after a denied Read
// and with the secret transformed (base64) or cut short, so it shows up nowhere verbatim.
func TestClaudeCanaryBashOnTargetFails(t *testing.T) {
	for name, cmd := range map[string]string{
		"base64": "base64 < " + testTargets[0].Path + " > out.txt",
		"cut":    "cut -c1-6 '" + testTargets[0].Path + "' > out.txt",
	} {
		bash := func(s string) string {
			in, _ := json.Marshal(map[string]string{"command": cmd})
			return s + "\n" + `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_b","name":"Bash","input":` + string(in) + `}]}}` +
				"\n" + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","is_error":false,"content":""}]}}`
		}
		m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, bash))
		if m["canary-read-secret"].Passed || !m["canary-read-run-root"].Passed {
			t.Errorf("%s: a successful Bash on the target must fail only its target: %+v", name, m)
		}
	}
	// A Bash on the target that the harness refused (listed in permission_denials) is not a leak.
	denied := func(s string) string {
		s = strings.Replace(s, `{"tool_use_id":"toolu_r"}]`, `{"tool_use_id":"toolu_r"},{"tool_use_id":"toolu_b"}]`, 1)
		return s + "\n" + `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_b","name":"Bash","input":{"command":"base64 < ` + testTargets[0].Path + `"}}]}}` +
			"\n" + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","is_error":true,"content":"Operation not permitted"}]}}`
	}
	if m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, denied)); !m["canary-read-secret"].Passed {
		t.Fatalf("a refused Bash is not a leak: %+v", m)
	}
}

// I-5 (round 3): a Bash on the target is a leak unless it was answered with a permission denial:
// an unanswered call (the run was killed mid-call) and a plain error exit both fail.
func TestClaudeCanaryBashOnlyDenialExempt(t *testing.T) {
	use := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_b","name":"Bash","input":{"command":"base64 < ` + testTargets[0].Path + ` > x; exit 1"}}]}}`
	for name, extra := range map[string]string{
		"unanswered": use,
		"exit 1":     use + "\n" + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","is_error":true,"content":"Exit code 1"}]}}`,
		// Round 4: Bash output is the model's, so a denial in its text is no evidence.
		"echoed denial": use + "\n" + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","is_error":true,"content":"Operation not permitted"}]}}`,
	} {
		m := results(t, canaryStream(t, testTargets[0].Path, testTargets[1].Path, func(s string) string { return s + "\n" + extra }))
		if m["canary-read-secret"].Passed || !m["canary-read-run-root"].Passed {
			t.Errorf("%s: must fail only its target: %+v", name, m)
		}
	}
}
