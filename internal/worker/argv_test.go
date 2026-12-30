package worker

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var argvLayout = Layout{Root: "/runs/r1", Work: "/runs/r1/work", Tmp: "/runs/r1/tmp", Git: "/runs/r1/git"}

// argvTask is a sample task.json; none of its text may reach argv.
var argvTask = map[string]any{
	"scope":          "Summarize the quarterly numbers in notes.md",
	"allowed":        []any{"Read the inputs under .peerpulse/in"},
	"not_allowed":    []any{"Do not contact anyone"},
	"expected_files": []any{"summary-output.md"},
}

func assertNoTaskText(t *testing.T, argv []string) {
	t.Helper()
	needles := []string{prompt, "PeerPulse worker", "quarterly numbers", "Read the inputs", "Do not contact", "summary-output.md", "task.json"}
	for _, a := range argv {
		for _, n := range needles {
			if strings.Contains(a, n) {
				t.Errorf("argv element %q contains task text %q", a, n)
			}
		}
	}
}

func TestClaudeArgvExact(t *testing.T) {
	b := Binary{Path: "/opt/claude/2.1.318"}
	got := claudeArgv(b, argvLayout, RunOptions{Model: "claude-test-model"})
	want := []string{"/opt/claude/2.1.318",
		"-p", "--model", "claude-test-model", "--restricted", "--safe-mode", "--strict-mcp-config",
		"--disable-slash-commands", "--no-chrome", "--tools", "Read,Write,Edit,Glob,Grep",
		"--permission-mode", "acceptEdits", "--permission-prompts", "none",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
	if !slices.Equal(got, want) {
		t.Fatalf("claude argv\n got %q\nwant %q", got, want)
	}
	assertNoTaskText(t, got)

	noModel := claudeArgv(b, argvLayout, RunOptions{})
	wantNoModel := []string{"/opt/claude/2.1.318",
		"-p", "--restricted", "--safe-mode", "--strict-mcp-config",
		"--disable-slash-commands", "--no-chrome", "--tools", "Read,Write,Edit,Glob,Grep",
		"--permission-mode", "acceptEdits", "--permission-prompts", "none",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
	if !slices.Equal(noModel, wantNoModel) {
		t.Fatalf("claude argv without a model\n got %q\nwant %q", noModel, wantNoModel)
	}

	shell := claudeArgv(b, argvLayout, RunOptions{Model: "claude-test-model", AllowShell: true})
	wantShell := []string{"/opt/claude/2.1.318",
		"-p", "--model", "claude-test-model", "--restricted", "--safe-mode", "--strict-mcp-config",
		"--disable-slash-commands", "--no-chrome", "--tools", "Read,Write,Edit,Glob,Grep,Bash",
		"--permission-mode", "acceptEdits", "--permission-prompts", "none",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose",
		"--settings", claudeShellSettings(argvLayout)}
	if !slices.Equal(shell, wantShell) {
		t.Fatalf("claude shell argv\n got %q\nwant %q", shell, wantShell)
	}
	assertNoTaskText(t, shell)

	for _, f := range claudeRequiredFlags {
		if !slices.Contains(wantShell, f) {
			t.Errorf("required flag %s is not in the argv", f)
		}
	}
	for _, a := range wantShell {
		if strings.HasPrefix(a, "-") && !slices.Contains(claudeRequiredFlags, a) {
			t.Errorf("argv flag %s is not in claudeRequiredFlags", a)
		}
	}
}

func TestClaudeShellSettingsExact(t *testing.T) {
	var got map[string]any
	if err := json.Unmarshal([]byte(claudeShellSettings(argvLayout)), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"sandbox": map[string]any{
		"enabled":                   true,
		"enableWeakerNestedSandbox": false,
		"excludedCommands":          []any{},
		"failIfUnavailable":         true,
		"allowUnsandboxedCommands":  false,
		"filesystem": map[string]any{
			"denyRead": []any{"/"},
			"allowRead": []any{"/runs/r1/work", "/runs/r1/tmp",
				"/bin", "/sbin", "/usr", "/System", "/Library/Apple", "/private/etc", "/private/var/db/timezone", "/dev"},
			"allowWrite": []any{"/runs/r1/work", "/runs/r1/tmp"},
		},
		"network": map[string]any{"allowUnixSockets": []any{}, "allowedDomains": []any{},
			"allowAllUnixSockets": false, "allowLocalBinding": false},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings\n got %#v\nwant %#v", got, want)
	}
}

func TestClaudeEnvAddsAutoupdaterOnly(t *testing.T) {
	t.Setenv("PEERPULSE_SECRET", "x")
	env := claudeEnv(argvLayout, "/runs", RunOptions{AuthEnv: map[string]string{"DISABLE_AUTOUPDATER": "0"}})
	if !slices.Contains(env, "DISABLE_AUTOUPDATER=1") || slices.Contains(env, "DISABLE_AUTOUPDATER=0") {
		t.Fatalf("env %q: DISABLE_AUTOUPDATER must be 1", env)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "PEERPULSE_") {
			t.Fatalf("env leaked %s", kv)
		}
	}
	if env[len(env)-1] != "PP_RUN=r1" {
		t.Fatalf("PP_RUN must be last: %q", env)
	}
}

// Owner ruling O-1 (2026-12-08): Claude 2.1.318 finds its keychain login by $USER, so Claude, and
// only Claude, gets USER, taken from the OS account: never from our environment or AuthEnv.
func TestClaudeEnvUserFromOSAccount(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.Username == "" {
		t.Skip("no OS account name")
	}
	t.Setenv("USER", "spoofed")
	env := claudeEnv(argvLayout, "/runs", RunOptions{AuthEnv: map[string]string{"USER": "also-spoofed"}})
	var got []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "USER=") {
			got = append(got, kv)
		}
	}
	if !slices.Equal(got, []string{"USER=" + u.Username}) {
		t.Fatalf("claude env USER entries %q, want exactly USER=%s", got, u.Username)
	}
	for _, kv := range codexEnv(argvLayout, "/runs", RunOptions{}) {
		if strings.HasPrefix(kv, "USER=") {
			t.Fatalf("codex env must not carry USER: %q", kv)
		}
	}
}

func TestCodexArgvExact(t *testing.T) {
	b := Binary{Path: "/opt/codex/0.161.0/codex"}
	got := codexArgv(b, argvLayout, []string{"apps", "hooks"})
	want := []string{"/opt/codex/0.161.0/codex",
		"exec", "-", "-C", "/runs/r1/work", "--skip-git-repo-check", "--ephemeral",
		"--ignore-user-config", "--ignore-rules", "--strict-config", "--json", "-m", "gpt-5.5",
		"-c", `approval_policy="never"`,
		"-c", `web_search="disabled"`,
		"-c", `allow_login_shell=false`,
		"-c", `shell_environment_policy.inherit="core"`,
		"-c", `default_permissions="peerpulse"`,
		"-c", `permissions.peerpulse.filesystem={":root"="deny",":minimal"="read",":slash_tmp"="deny","/private/var/tmp"="deny","/runs/r1/work"="write","/runs/r1/tmp"="write"}`,
		"-c", `permissions.peerpulse.network={enabled=false}`,
		"-c", `skills.include_instructions=false`,
		"--disable", "apps", "--disable", "hooks"}
	if !slices.Equal(got, want) {
		t.Fatalf("codex argv\n got %q\nwant %q", got, want)
	}
	assertNoTaskText(t, got)
	// The legacy sandbox mode cannot be combined with default_permissions in 0.161.
	for _, a := range got {
		if a == "-s" || a == "--sandbox" || strings.Contains(a, "sandbox_workspace_write") {
			t.Errorf("legacy sandbox flag %q present", a)
		}
	}
	if none := codexArgv(b, argvLayout, nil); slices.Contains(none, "--disable") {
		t.Errorf("no disable list must give no --disable: %q", none)
	}
	for _, f := range codexExecRequiredFlags {
		if !slices.Contains(want, f) {
			t.Errorf("required flag %s is not in the argv", f)
		}
	}
}

func TestCodexPathsAreQuoted(t *testing.T) {
	l := Layout{Work: `/r/a"b\c/work`, Tmp: "/r/t"}
	got := codexConfigFlags(l, nil)
	want := `permissions.peerpulse.filesystem={":root"="deny",":minimal"="read",":slash_tmp"="deny","/private/var/tmp"="deny","/r/a\"b\\c/work"="write","/r/t"="write"}`
	if !slices.Contains(got, want) {
		t.Fatalf("flags %q lack %s", got, want)
	}
}

// pairs returns the -c and --disable flag pairs of argv, in order.
func pairs(argv []string) []string {
	var out []string
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" || argv[i] == "--disable" {
			out = append(out, argv[i]+" "+argv[i+1])
			i++
		}
	}
	return out
}

func TestCodexSandboxSharesConfigFlags(t *testing.T) {
	b := Binary{Path: "/opt/codex"}
	disable := []string{"apps", "memories"}
	exec := codexArgv(b, argvLayout, disable)
	sb := codexSandboxArgv(b, argvLayout, disable, "/runs/r1/tmp/pp-probe", "__probe", "read", "/x")
	if !slices.Equal(pairs(exec), pairs(sb)) || len(pairs(sb)) != 10 {
		t.Fatalf("exec and sandbox -c/--disable sets differ\nexec %q\n  sb %q", pairs(exec), pairs(sb))
	}
	// 0.161 requires a named profile: -P peerpulse is the profile the shared -c set defines.
	wantHead := []string{"/opt/codex", "sandbox", "-P", "peerpulse", "-C", "/runs/r1/work"}
	wantTail := []string{"--", "/runs/r1/tmp/pp-probe", "__probe", "read", "/x"}
	if !slices.Equal(sb[:6], wantHead) || !slices.Equal(sb[len(sb)-5:], wantTail) {
		t.Fatalf("sandbox argv %q", sb)
	}
	for _, f := range codexSandboxRequiredFlags {
		if !slices.Contains(sb, f) {
			t.Errorf("required flag %s is not in the sandbox argv", f)
		}
	}
	if !slices.Contains(codexSandboxRequiredFlags, "-P") {
		t.Error("-P must be a required sandbox flag")
	}
	if len(sb) != 6+20+5 {
		t.Fatalf("sandbox argv has extra elements: %q", sb)
	}
}

func TestCodexEnvIsAllowlist(t *testing.T) {
	t.Setenv("PEERPULSE_SECRET", "x")
	t.Setenv("OPENAI_API_KEY", "x")
	env := codexEnv(argvLayout, "/runs", RunOptions{})
	for _, kv := range env {
		if strings.HasPrefix(kv, "PEERPULSE_") || strings.HasPrefix(kv, "OPENAI_") || strings.HasPrefix(kv, "DISABLE_AUTOUPDATER") {
			t.Fatalf("env has %s", kv)
		}
	}
	if !slices.Equal(env, Env(argvLayout, "/runs", nil)) {
		t.Fatalf("codex env %q differs from Env", env)
	}
}

func TestCodexProbeEnvUsesEmptyRunLocalHome(t *testing.T) {
	runs := t.TempDir()
	l, err := NewLayout(runs, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("PEERPULSE_SECRET", "x")
	want := filepath.Join(l.Tmp, "codex-home")
	for round := 0; round < 2; round++ {
		env, err := codexProbeEnv(l)
		if err != nil {
			t.Fatal(err)
		}
		var homes []string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
				homes = append(homes, v)
			}
			if strings.HasPrefix(kv, "PEERPULSE_") {
				t.Fatalf("env has %s", kv)
			}
		}
		if len(homes) != 1 || homes[0] != want || strings.Contains(homes[0], ".codex") {
			t.Fatalf("CODEX_HOME %q, want only %s", homes, want)
		}
		fi, err := os.Lstat(want)
		if err != nil || !fi.IsDir() || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700) { // Windows has no Unix modes
			t.Fatalf("codex home %v %v", fi, err)
		}
		if ents, _ := os.ReadDir(want); len(ents) != 0 {
			t.Fatalf("codex home not fresh: %v", ents)
		}
		if !slices.Equal(env, Env(l, runs, map[string]string{"CODEX_HOME": want})) {
			t.Fatalf("probe env %q is not the allowlist plus CODEX_HOME", env)
		}
		os.WriteFile(filepath.Join(want, "config.toml"), []byte("x"), 0o600) // must be gone next round
	}
}

func TestCodexPeerpulsePathQuotingAndShape(t *testing.T) {
	l := Layout{Work: "/Users/a b/.peerpulse/runs/0f/work", Tmp: "/Users/a b/.peerpulse/runs/0f/tmp"}
	var fs string
	for _, f := range codexConfigFlags(l, nil) {
		if v, ok := strings.CutPrefix(f, "permissions.peerpulse.filesystem="); ok {
			fs = v
		}
	}
	want := `{":root"="deny",":minimal"="read",":slash_tmp"="deny","/private/var/tmp"="deny","/Users/a b/.peerpulse/runs/0f/work"="write","/Users/a b/.peerpulse/runs/0f/tmp"="write"}`
	if fs != want {
		t.Fatalf("filesystem value\n got %s\nwant %s", fs, want)
	}
	// The value must be one TOML inline table of quoted keys and known access words; if it did not
	// parse, codex -c would silently fall back to a raw string.
	shape := regexp.MustCompile(`^\{"(?:[^"\\]|\\.)*"="(?:deny|read|write)"(?:,"(?:[^"\\]|\\.)*"="(?:deny|read|write)")*\}$`)
	for _, layout := range []Layout{l, argvLayout, {Work: `/r/a"b\c/work`, Tmp: "/r/t"}} {
		for _, f := range codexConfigFlags(layout, nil) {
			if v, ok := strings.CutPrefix(f, "permissions.peerpulse.filesystem="); ok && !shape.MatchString(v) {
				t.Errorf("not an inline table of quoted keys: %s", v)
			}
		}
	}
}

func TestCodexRefusesNonUTF8Paths(t *testing.T) {
	l := Layout{Work: "/r/bad\xff/work", Tmp: "/r/t"}
	got := codexConfigFlags(l, nil)
	want := `permissions.peerpulse.filesystem={":root"="deny",":minimal"="read",":slash_tmp"="deny","/private/var/tmp"="deny","/r/t"="write"}`
	if !slices.Contains(got, want) {
		t.Fatalf("a non-UTF-8 writable root must be left out (fail closed), got %q", got)
	}
	if _, ok := tomlString("a\xffb"); ok {
		t.Fatal("tomlString accepted invalid UTF-8")
	}
}

func TestClaudeSettingsRefuseNonUTF8Paths(t *testing.T) {
	var got struct {
		Sandbox struct {
			Filesystem struct{ AllowRead, AllowWrite []string }
		}
	}
	l := Layout{Work: "/r/bad\xff/work", Tmp: "/r/t"}
	if err := json.Unmarshal([]byte(claudeShellSettings(l)), &got); err != nil {
		t.Fatal(err)
	}
	fs := got.Sandbox.Filesystem
	if !slices.Equal(fs.AllowWrite, []string{"/r/t"}) || slices.ContainsFunc(fs.AllowRead, func(s string) bool { return strings.Contains(s, "bad") }) {
		t.Fatalf("a non-UTF-8 path must be left out (fail closed): read %q write %q", fs.AllowRead, fs.AllowWrite)
	}
}

func TestCodexFeaturesExactSet(t *testing.T) {
	const v = "codex-cli 0.161.0"
	base := []string{"item_ids", "resize_all_images", "terminal_resize_reflow", "tool_search_always_defer_mcp_tools", "tui_app_server"}
	if !slices.Equal(codexAllowedFeatures, []string{"shell_tool", "unified_exec"}) {
		t.Fatalf("allowlist = %q", codexAllowedFeatures)
	}
	ok := append([]string{"unified_exec", "shell_tool"}, base...)
	slices.Reverse(ok) // order does not matter
	if err := codexFeaturesOK(v, ok); err != nil {
		t.Fatalf("allowlist plus the pinned baseline must pass: %v", err)
	}
	for name, on := range map[string][]string{
		"extra feature":       append(slices.Clone(ok), "apps"),
		"allowlisted missing": slices.DeleteFunc(slices.Clone(ok), func(s string) bool { return s == "unified_exec" }),
		"baseline missing":    slices.DeleteFunc(slices.Clone(ok), func(s string) bool { return s == "item_ids" }),
		"baseline grew":       append(slices.Clone(ok), "sqlite"),
		"duplicate":           append(slices.Clone(ok), "shell_tool"),
	} {
		if err := codexFeaturesOK(v, on); err == nil {
			t.Errorf("%s: must fail closed", name)
		}
	}
	for _, unknown := range []string{"codex-cli 0.162.0", "0.161.0", ""} {
		if err := codexFeaturesOK(unknown, ok); err == nil {
			t.Errorf("version %q has no baseline: must fail closed", unknown)
		}
	}
}

// Owner ruling O-4 (2026-12-08): Codex runs gpt-5.5, the one bundled model whose tool calls do not
// need the code-mode host; it must be in the catalog exactly once with tool_mode explicitly null.
func TestCodexModelOK(t *testing.T) {
	cat := func(models string) []byte { return []byte(`{"models":[` + models + `]}`) }
	ok := `{"slug":"gpt-5.5","tool_mode":null}`
	code := `{"slug":"gpt-6-sol","tool_mode":"code_mode_only"}`
	if codexModel != "gpt-5.5" {
		t.Fatalf("codexModel = %q", codexModel)
	}
	if err := codexModelOK(cat(code+","+ok), "gpt-5.5"); err != nil {
		t.Fatalf("gpt-5.5 with tool_mode null must pass: %v", err)
	}
	// `codex debug models` omits null fields: absent counts as null, but only while another model
	// still carries tool_mode, which proves the field has not been renamed.
	if err := codexModelOK(cat(code+`,{"slug":"gpt-5.5"}`), "gpt-5.5"); err != nil {
		t.Fatalf("gpt-5.5 without tool_mode (null omitted) must pass: %v", err)
	}
	for name, c := range map[string][]byte{
		"code mode":       cat(`{"slug":"gpt-5.5","tool_mode":"code_mode_only"}`),
		"other mode":      cat(`{"slug":"gpt-5.5","tool_mode":"mixed"}`),
		"field renamed":   cat(`{"slug":"gpt-6-sol","mode":"code_mode_only"},{"slug":"gpt-5.5"}`),
		"missing":         cat(code),
		"twice":           cat(ok + "," + ok),
		"empty":           cat(""),
		"not json":        []byte("models: gpt-5.5"),
		"no models array": []byte(`{"slug":"gpt-5.5","tool_mode":null}`),
	} {
		if err := codexModelOK(c, "gpt-5.5"); err == nil {
			t.Errorf("%s: must fail closed", name)
		}
	}
}
