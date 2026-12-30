package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// codexAllowedFeatures are the only Codex features that may be on; every other one gets --disable.
// unified_exec (stable) stays on in 0.161 whatever the flags; the owner accepted it (2026-12-07).
var codexAllowedFeatures = []string{"shell_tool", "unified_exec"}

// codexRemovedBaseline is, per exact `codex --version` output, the "removed"-stage features that
// report on and cannot be turned off (owner decision, 2026-12-07). A version without an entry
// cannot run.
var codexRemovedBaseline = map[string][]string{
	"codex-cli 0.161.0": {"item_ids", "resize_all_images", "terminal_resize_reflow",
		"tool_search_always_defer_mcp_tools", "tui_app_server"},
}

// codexKnownFeatures is, per exact `codex --version` output, every feature `codex features list`
// reports (captured model-free with an empty CODEX_HOME). Every one outside codexAllowedFeatures
// gets --disable; a listed feature outside this set refuses the run, on or off.
var codexKnownFeatures = map[string][]string{
	"codex-cli 0.161.0": {"agent_message_board", "analytics_plan_history", "api_key_cyber_access_programs",
		"api_key_model_discovery", "apply_patch_freeform", "apply_patch_preserve_line_endings",
		"apply_patch_streaming_events", "apps", "apps_mcp_path_override", "artifact", "auth_elicitation",
		"background_paginated_rollout_migration", "bedrock_setup_wizard", "browser_annotation_api",
		"browser_use", "browser_use_external", "browser_use_full_cdp_access", "chronicle", "cli_daybreak",
		"code_mode", "code_mode_buffered_exec", "code_mode_host", "code_mode_interrupt", "code_mode_only",
		"code_mode_prewarm", "codex_apps_mcp_2026_07_28", "codex_git_commit", "collaboration_modes",
		"compaction_image_budget", "computer_use", "concurrent_reasoning_summaries", "content_item_kinds",
		"context_management", "current_time_reminder", "cwd_relative_turn_diffs", "daemon_auto_start",
		"default_mode_request_user_input", "defer_mailbox_preemption", "deferred_executor",
		"deferred_tool_world_state", "elevated_windows_sandbox", "enable_fanout", "enable_mcp_apps",
		"enable_request_compression", "exec_permission_approvals", "executed_tool_call_metadata",
		"executor_capability_discovery", "experimental_windows_sandbox", "external_agent_memory_import",
		"external_migration", "fast_mode", "goals", "guardian_approval",
		"guardian_conversation_history_tools", "guardian_enhanced_node_repl_transcripts", "guardian_ext",
		"guardian_node_repl_transcript_images", "guardian_reuse_parent_compaction",
		"guardian_root_handoff_context", "guardianv2", "guardianv2.thread_context", "hooks",
		"image_detail_original", "image_generation", "image_resize_notice", "in_app_browser",
		"in_app_chat", "in_app_dictation", "in_app_local_automation", "in_app_updates", "in_app_voice",
		"instant_interrupt", "item_ids", "js_repl", "js_repl_tools_only", "local_thread_store_compression",
		"local_thread_store_shared_compression", "login_shell_package_path", "mcp_2026_07_28",
		"mcp_oauth_refresh_coordination", "memories", "mentions_v2", "model_catalog_in_context",
		"multi_agent", "multi_agent_mode", "multi_agent_v2", "network_proxy",
		"non_prefixed_mcp_tool_names", "nonfatal_clock_read_errors", "omit_app_server_notification_media",
		"personality", "plugin_hooks", "plugin_sharing", "plugins", "powershell_shell_version",
		"prefer_mxc", "prevent_idle_sleep", "psp", "realtime_conversation", "reasoning_effort_override",
		"recommended_plugins", "remote_compaction_v2", "remote_control", "remote_models", "remote_plugin",
		"request_permissions_tool", "request_rule", "resize_all_images", "respect_system_proxy",
		"responses_websockets", "responses_websockets_v2", "retain_client_developer_messages",
		"rollout_budget", "runtime_metrics", "search_tool", "secret_auth_storage", "send_async_message",
		"send_message_to_user_async", "shell_snapshot", "shell_snapshot_v2", "shell_tool",
		"shell_zsh_fork", "skill_env_var_dependency_prompt", "skill_mcp_dependency_install",
		"skill_search", "skip_host_skill_discovery", "sleep_tool", "sqlite", "standalone_web_search",
		"steer", "step_model_switching", "system_proxy_fallback", "terminal_resize_reflow",
		"terminal_visualization_instructions", "token_budget", "tool_call_mcp_elicitation", "tool_search",
		"tool_search_always_defer_mcp_tools", "tool_suggest", "transcript_v2", "tui_app_server",
		"unavailable_dummy_tools", "unbounded_connection_retries", "undo", "unified_exec",
		"unified_exec_tty", "unified_exec_zsh_fork", "unified_image_budget", "use_agent_identity",
		"use_legacy_landlock", "use_linux_sandbox_bwrap", "use_xaa", "view_image", "web_search_cached",
		"web_search_request", "windows_sandbox_service", "workspace_dependencies",
		"workspace_owner_usage_nudge", "worktrees", "write_stdin_approval"},
}

// codexDisable is every known feature of version outside codexAllowedFeatures, sorted. A version
// without a pinned list cannot run.
func codexDisable(version string) ([]string, error) {
	known, ok := codexKnownFeatures[version]
	if !ok {
		return nil, fmt.Errorf("no pinned feature list for codex version %q", version)
	}
	var d []string
	for _, f := range known {
		if !slices.Contains(codexAllowedFeatures, f) {
			d = append(d, f)
		}
	}
	slices.Sort(d)
	return d, nil
}

// codexModel is the only model Codex workers run (owner ruling O-4, 2026-12-08). In 0.161 every
// other bundled model is tool_mode "code_mode_only", whose tool calls need the code-mode host, a
// separate execution component that stays disabled.
const codexModel = "gpt-5.5"

// codexModelOK checks `codex debug models --bundled` output: slug must appear exactly once and its
// tool_mode must be null. That output omits null fields, so an absent tool_mode counts as null, but
// only while another model still carries the key (proof it was not renamed). Anything else fails.
func codexModelOK(catalog []byte, slug string) error {
	var c struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		return fmt.Errorf("codex model catalog: %w", err)
	}
	n, keyed := 0, false
	var mine map[string]json.RawMessage
	for _, m := range c.Models {
		if _, ok := m["tool_mode"]; ok {
			keyed = true
		}
		var s string
		if json.Unmarshal(m["slug"], &s) == nil && s == slug {
			n, mine = n+1, m
		}
	}
	if n != 1 {
		return fmt.Errorf("codex model %s appears %d times in the catalog, want 1", slug, n)
	}
	if !keyed {
		return fmt.Errorf("codex model catalog has no tool_mode field: schema changed")
	}
	if tm, ok := mine["tool_mode"]; ok && string(tm) != "null" {
		return fmt.Errorf("codex model %s: tool_mode %s, want null", slug, tm)
	}
	return nil
}

// codexFeaturesOK passes only if the features that are on (from `codex features list` with the full
// flag set) are exactly the allowlist plus this version's pinned baseline. Anything else fails closed.
func codexFeaturesOK(version string, on []string) error {
	base, ok := codexRemovedBaseline[version]
	if !ok {
		return fmt.Errorf("no pinned feature baseline for codex version %q", version)
	}
	want := slices.Sorted(slices.Values(slices.Concat(codexAllowedFeatures, base)))
	if got := slices.Sorted(slices.Values(on)); !slices.Equal(got, want) {
		return fmt.Errorf("codex features on %q, want exactly %q", got, want)
	}
	return nil
}

// codexExecRequiredFlags must all appear in `codex exec --help`; codexSandboxRequiredFlags in
// `codex sandbox --help`.
var (
	codexExecRequiredFlags = []string{"-C", "--skip-git-repo-check", "--ephemeral", "--ignore-user-config",
		"--ignore-rules", "--strict-config", "--json", "-m", "-c", "--disable"}
	codexSandboxRequiredFlags = []string{"-P", "-C", "-c", "--disable"}
)

// codexConfigFlags is the only source of the -c and --disable flags, so `codex exec` and the
// model-free `codex sandbox` probes run under the same effective policy. The sandbox is the
// "peerpulse" permission profile alone: in 0.161, `-s` and default_permissions cannot both be set.
func codexConfigFlags(l Layout, disable []string) []string {
	// ":minimal"="read" (platform system paths) and network={enabled=false} are provisional until
	// the live tests (live_test.go) confirm them on 0.161. Codex 0.161 makes /tmp and /private/var/tmp
	// writable on its own (verified model-free); both denies are required, and the run's own paths,
	// being more specific, stay writable even when they sit under /tmp.
	fs := `{":root"="deny",":minimal"="read",":slash_tmp"="deny","/private/var/tmp"="deny"`
	for _, root := range []string{l.Work, l.Tmp} {
		if q, ok := tomlString(root); ok { // a non-UTF-8 root is left out: fail closed, not writable
			fs += "," + q + `="write"`
		}
	}
	fs += "}"
	f := []string{
		"-c", `approval_policy="never"`,
		"-c", `web_search="disabled"`,
		"-c", `allow_login_shell=false`,
		"-c", `shell_environment_policy.inherit="core"`,
		"-c", `default_permissions="peerpulse"`,
		"-c", "permissions.peerpulse.filesystem=" + fs,
		"-c", `permissions.peerpulse.network={enabled=false}`,
		// 0.161 lists host skills (~/.agents/skills, CODEX_HOME/skills) in the prompt even with
		// --ignore-user-config; verified model-free with `codex debug prompt-input`.
		"-c", `skills.include_instructions=false`,
	}
	for _, d := range disable {
		f = append(f, "--disable", d)
	}
	return f
}

// tomlString quotes s as a TOML basic string; JSON's escapes are a subset TOML accepts. It refuses
// invalid UTF-8, which JSON would silently turn into a different path.
func tomlString(s string) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	b, _ := json.Marshal(s)
	return string(b), true
}

// codexArgv is the Isolated-profile argv; the permission profile replaces -s workspace-write, and
// -m is always codexModel (owner ruling O-4): no other model is ever passed. --json makes stdout
// the event stream. The prompt is read from stdin ("-"), never from argv.
func codexArgv(b Binary, l Layout, disable []string) []string {
	argv := []string{b.Path, "exec", "-", "-C", l.Work, "--skip-git-repo-check", "--ephemeral",
		"--ignore-user-config", "--ignore-rules", "--strict-config", "--json", "-m", codexModel}
	return append(argv, codexConfigFlags(l, disable)...)
}

// codexSandboxArgv runs command under `codex sandbox` with exactly codexArgv's -c/--disable set.
// 0.161 requires a named profile: -P selects the "peerpulse" profile those flags define.
func codexSandboxArgv(b Binary, l Layout, disable []string, command ...string) []string {
	argv := append([]string{b.Path, "sandbox", "-P", "peerpulse", "-C", l.Work}, codexConfigFlags(l, disable)...)
	return append(append(argv, "--"), command...)
}

// codexProbeEnv is the environment for `codex sandbox` and `codex features list`, which accept no
// --ignore-user-config: the allowlist plus CODEX_HOME at a fresh, empty RUN/tmp/codex-home (0700),
// so they see no user config, like exec. Neither needs auth. The pre-run `features list` check
// in the adapter must use it.
func codexProbeEnv(l Layout) ([]string, error) {
	home := filepath.Join(l.Tmp, "codex-home")
	if err := os.RemoveAll(home); err != nil {
		return nil, err
	}
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, err
	}
	return Env(l, filepath.Dir(l.Root), map[string]string{"CODEX_HOME": home}), nil
}

// codexEnv is the allowlisted environment plus the auth variable, if the owner chose one.
func codexEnv(l Layout, runsRoot string, o RunOptions) []string {
	return Env(l, runsRoot, o.AuthEnv)
}

type codexFeature struct {
	Stage string
	On    bool
}

var featureNameRE = regexp.MustCompile(`^[a-z0-9_.]{1,64}$`)

// parseFeatures parses `codex features list` rows of NAME STAGE... true|false; any other non-empty
// row fails. Errors are fixed text: a row is vendor output.
func parseFeatures(out string) (map[string]codexFeature, error) {
	res := map[string]codexFeature{}
	for _, line := range strings.Split(out, "\n") {
		fs := strings.Fields(line)
		if len(fs) == 0 {
			continue
		}
		last := fs[len(fs)-1]
		if len(fs) < 3 || (last != "true" && last != "false") || !featureNameRE.MatchString(fs[0]) {
			return nil, errors.New("codex features list: a row did not parse")
		}
		if _, dup := res[fs[0]]; dup { // keeping either row could hide a feature that is on
			return nil, errors.New("codex features list: a feature is listed twice")
		}
		res[fs[0]] = codexFeature{Stage: strings.Join(fs[1:len(fs)-1], " "), On: last == "true"}
	}
	if len(res) == 0 {
		return nil, errors.New("codex features list: no feature rows")
	}
	return res, nil
}

// checkFeatures gates parsed `features list` output (run with the full flag set): only known
// features, all of them, and on exactly the allowlist plus the version's removed baseline.
func checkFeatures(version string, fs map[string]codexFeature) error {
	known := codexKnownFeatures[version]
	allowed := slices.Concat(codexAllowedFeatures, codexRemovedBaseline[version])
	var on []string
	for _, name := range slices.Sorted(maps.Keys(fs)) {
		switch {
		case fs[name].On && !slices.Contains(allowed, name):
			return fmt.Errorf("codex feature %s is on", name)
		case !slices.Contains(known, name):
			return fmt.Errorf("codex feature %s is unknown to this version's pinned list", name)
		case fs[name].On:
			on = append(on, name)
		}
	}
	if len(fs) != len(known) {
		return errors.New("codex features list does not match the pinned list")
	}
	return codexFeaturesOK(version, on)
}

// Codex is the Codex CLI adapter. It is fail-closed by its gates: PreRun refuses every run until
// the effective catalog offers codexModel without code mode.
type Codex struct {
	// Dir is the PeerPulse config folder, the target of the config probes; "" fails them.
	Dir string
	// Helper is the peerpulse binary copied into each run as the probe helper; "" is this process.
	Helper string
}

func (c *Codex) Vendor() string { return "codex" }

// Resolve is the binary Detect would check, found without running anything.
func (c *Codex) Resolve() (string, error) { return resolveVendor("codex") }

// codexOut caps what is kept of a model-free command's stdout; more fails the command.
const codexOut = 16 << 20

// run runs a model-free codex command with env in dir and returns its stdout. Stderr is dropped:
// vendor text never reaches an error.
func codexRun(ctx context.Context, argv, env []string, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = env, dir
	var out bytes.Buffer
	w := &capWriter{w: &out, n: codexOut}
	cmd.Stdout, cmd.WaitDelay = w, 5*time.Second
	if err := cmd.Run(); err != nil {
		return "", err
	}
	if w.over {
		return "", errors.New("output too large")
	}
	return out.String(), nil
}

var codexVersionRE = regexp.MustCompile(`^codex-cli ([0-9]+\.[0-9]+\.[0-9]+)$`)

// Detect resolves `codex` on PATH to its versioned binary, reads --version, and requires every
// flag of the exec argv in `exec --help` and of the probe argv in `sandbox --help`.
func (c *Codex) Detect() (Binary, error) {
	path, err := resolveVendor("codex")
	if err != nil {
		return Binary{}, err
	}
	ctx := context.Background()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	out, err := codexRun(ctx, []string{path, "--version"}, env, "")
	version := strings.TrimSpace(out)
	m := codexVersionRE.FindStringSubmatch(version)
	if err != nil || m == nil {
		return Binary{}, errors.New("codex --version did not report a codex-cli version")
	}
	for _, h := range []struct {
		sub   string
		flags []string
	}{{"exec", codexExecRequiredFlags}, {"sandbox", codexSandboxRequiredFlags}} {
		help, err := codexRun(ctx, []string{path, h.sub, "--help"}, env, "")
		if err != nil {
			return Binary{}, fmt.Errorf("codex %s --help failed", h.sub)
		}
		for _, flag := range h.flags {
			if !regexp.MustCompile(`(?m)(^|[\s,])` + regexp.QuoteMeta(flag) + `([\s,=]|$)`).MatchString(help) {
				return Binary{}, fmt.Errorf("codex %s lacks %s", m[1], flag)
			}
		}
	}
	return hashBinary(path, version)
}

var htmlCommentRE = regexp.MustCompile(`(?s)<!--.*?-->`)

// codexHome is CODEX_HOME as exec sees it with env: CODEX_HOME, else HOME/.codex ("" if neither).
func codexHome(env []string) string {
	home := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok && home == "" {
			home = filepath.Join(v, ".codex")
		}
	}
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			home = v
		}
	}
	return home
}

// codexAgentsOK refuses when CODEX_HOME (codexHome(env)) holds an AGENTS.md or AGENTS.override.md
// with anything but blank lines and HTML comments: exec injects it into the model as user
// instructions (review C-1). Unreadable counts as injected.
func codexAgentsOK(env []string) error {
	home := codexHome(env)
	if home == "" {
		return errors.New("codex: no HOME to find CODEX_HOME")
	}
	for _, name := range []string{"AGENTS.md", "AGENTS.override.md"} {
		data, err := readCapped(filepath.Join(home, name), 1<<20)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || strings.TrimSpace(htmlCommentRE.ReplaceAllString(string(data), "")) != "" {
			return fmt.Errorf("codex: ~/.codex/%s would be injected; empty it or remove it", name)
		}
	}
	return nil
}

// codexConfigOK refuses when CODEX_HOME/config.toml has any line but blanks and # comments:
// `debug models` reads it (provider, base_url, profiles) while exec ignores it, so the catalog gate
// could pass on another catalog (review I-1). Unreadable counts as present.
func codexConfigOK(env []string) error {
	home := codexHome(env)
	if home == "" {
		return errors.New("codex: no HOME to find CODEX_HOME")
	}
	refuse := errors.New("codex: ~/.codex/config.toml would change the model catalog the gate reads; move it aside")
	data, err := readCapped(filepath.Join(home, "config.toml"), 1<<20)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return refuse
	}
	for _, line := range strings.Split(string(data), "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			return refuse
		}
	}
	return nil
}

// readCapped reads a regular file of at most max bytes; anything else is an error.
func readCapped(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() > max {
		return nil, errors.New("not a small regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) > max {
		err = errors.New("too large")
	}
	return data, err
}

// codexPreRunTimeout bounds PreRun's two codex commands together: both are local, model-free
// listings that take about a second, so 60 s covers a cold start under load and still bounds a
// hang before every run. Variable for tests.
var codexPreRunTimeout = 60 * time.Second

// PreRun is model-free and runs before every run: the version must be pinned, no AGENTS.md may be
// injected, `features list` with the full flag set must show only the allowlist on, and exec's own
// catalog (`debug models` with exec's env and flags) must offer codexModel without code mode.
// features list accepts neither -C nor --ignore-user-config: it runs in work/ with the empty
// run-local CODEX_HOME (codexProbeEnv) instead.
func (c *Codex) PreRun(ctx context.Context, b Binary, l Layout) error {
	ctx, cancel := context.WithTimeout(ctx, codexPreRunTimeout)
	defer cancel()
	disable, err := codexDisable(b.Version)
	if err != nil {
		return err
	}
	if _, ok := codexRemovedBaseline[b.Version]; !ok {
		return fmt.Errorf("no pinned feature baseline for codex version %q", b.Version)
	}
	env, err := c.Env(l, filepath.Dir(l.Root), RunOptions{})
	if err != nil {
		return err
	}
	if err := codexAgentsOK(env); err != nil {
		return err
	}
	if err := codexConfigOK(env); err != nil {
		return err
	}
	penv, err := codexProbeEnv(l)
	if err != nil {
		return errors.New("codex: cannot prepare the features check")
	}
	out, err := codexRun(ctx, append([]string{b.Path, "features", "list"}, codexConfigFlags(l, disable)...), penv, l.Work)
	if err != nil {
		return errors.New("codex features list failed")
	}
	fs, err := parseFeatures(out)
	if err != nil {
		return err
	}
	if err := checkFeatures(b.Version, fs); err != nil {
		return err
	}
	return codexCatalogGate(ctx, b, l, env, disable)
}

// codexCatalogGate reads exec's effective catalog (`debug models` without --bundled, with exec's
// env and flags) and requires codexModel in it exactly once without code mode (owner ruling O-4).
func codexCatalogGate(ctx context.Context, b Binary, l Layout, env, disable []string) error {
	out, err := codexRun(ctx, append([]string{b.Path, "debug", "models"}, codexConfigFlags(l, disable)...), env, l.Work)
	if err != nil {
		return errors.New("codex model gate: codex debug models failed")
	}
	if codexModelOK([]byte(out), codexModel) != nil {
		return errors.New("codex model gate: the catalog does not offer " + codexModel + " exactly once without code mode")
	}
	return nil
}

// Argv is codexArgv with the version's disable list. An unpinned version gets an argv codex
// rejects before anything runs, so it can never start without its --disable set.
func (c *Codex) Argv(b Binary, l Layout, o RunOptions) []string {
	disable, err := codexDisable(b.Version)
	if err != nil {
		return []string{b.Path, "--peerpulse-unpinned-version"}
	}
	return codexArgv(b, l, disable)
}

// Env is codexEnv. It refuses a Model other than codexModel (owner ruling O-4) and any auth but
// the vendor's own login, so PreRun's env (an empty RunOptions) is exactly exec's.
func (c *Codex) Env(l Layout, runsRoot string, o RunOptions) ([]string, error) {
	if o.Model != "" && o.Model != codexModel {
		return nil, errors.New("codex runs only " + codexModel)
	}
	if o.Auth != "" && o.Auth != "keychain" {
		return nil, errors.New("unknown codex auth method")
	}
	if len(o.AuthEnv) != 0 { // the vendor login only; an AuthEnv could also move CODEX_HOME off what PreRun checked
		return nil, errors.New("codex takes no auth environment")
	}
	return codexEnv(l, runsRoot, o), nil
}

// Watch drains stdout: Codex is checked before the run, by PreRun.
func (c *Codex) Watch(_ Binary, _ RunOptions, stdout io.Reader) error {
	io.Copy(io.Discard, stdout)
	return nil
}

// Probe is model-free whatever withModel says: PreRun (plus the model choice), then every
// isolation probe under `codex sandbox` with exec's -c/--disable set, judged against its
// unsandboxed control.
func (c *Codex) Probe(ctx context.Context, b Binary, l Layout, o RunOptions, withModel bool) []ProbeResult {
	pre := ProbeResult{ID: "pre-run", Passed: true, Detail: "passed"}
	_, err := c.Env(l, filepath.Dir(l.Root), o)
	if err == nil {
		err = c.PreRun(ctx, b, l)
	}
	if err != nil {
		pre = ProbeResult{ID: "pre-run", Detail: clip(err.Error(), 1024, false)}
	}
	disable, err := codexDisable(b.Version)
	if err != nil {
		return []ProbeResult{pre, {ID: "sandbox-probes", Detail: "no pinned feature list for this version"}}
	}
	return append([]ProbeResult{pre}, codexSandboxProbes(ctx, c.Helper, c.Dir, b, l, disable)...)
}
