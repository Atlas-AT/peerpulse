package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// agentSetup describes how one agent host registers a stdio MCP server.
type agentSetup struct {
	label   string
	cli     string
	add     func(bin string, mcpArgs []string, scope string) []string
	manual  func(bin string, mcpArgs []string) string
	restart string
}

func quoteTOML(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return strings.Join(q, ", ")
}

var agentHosts = map[string]agentSetup{
	"claude": {label: "Claude Code", cli: "claude",
		add: func(bin string, mcpArgs []string, scope string) []string {
			return append([]string{"mcp", "add", "--scope", scope, "peerpulse", "--", bin}, mcpArgs...)
		},
		manual: func(bin string, mcpArgs []string) string {
			return "claude mcp add --scope user peerpulse -- " + shellJoin(append([]string{bin}, mcpArgs...))
		},
		restart: "Start a new Claude Code session, then ask: \"check PeerPulse\"."},
	"codex": {label: "Codex", cli: "codex",
		add: func(bin string, mcpArgs []string, _ string) []string {
			return append([]string{"mcp", "add", "peerpulse", "--", bin}, mcpArgs...)
		},
		manual: func(bin string, mcpArgs []string) string {
			return "Add to ~/.codex/config.toml:\n\n[mcp_servers.peerpulse]\ncommand = " + quoteTOML([]string{bin}) +
				"\nargs = [" + quoteTOML(mcpArgs) + "]\n"
		},
		restart: "Start a new Codex session, then ask: \"check PeerPulse\"."},
	// Command form from xAI's docs: https://docs.grok.com/build/features/mcp-servers and
	// https://docs.x.ai/developers/docs-mcp ("grok mcp add NAME -- COMMAND"; user scope is the default,
	// "--scope project" is the only other scope they list). docs.x.ai/developers/docs-mcp redirects to
	// docs.grok.com, which is how the publisher was confirmed.
	"grok": {label: "Grok Build", cli: "grok",
		add: func(bin string, mcpArgs []string, scope string) []string {
			args := []string{"mcp", "add"}
			if scope == "project" {
				args = append(args, "--scope", "project")
			}
			return append(append(args, "peerpulse", "--", bin), mcpArgs...)
		},
		manual: func(bin string, mcpArgs []string) string {
			return "grok mcp add peerpulse -- " + shellJoin(append([]string{bin}, mcpArgs...))
		},
		restart: "Start a new Grok session, then ask: \"check PeerPulse\"."},
}

// cmdSetup registers the built-in MCP server with an agent host by running
// that host's own CLI. It changes nothing else and never touches the network.
func cmdSetup(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "scope": flagValue, "print": flagBool}, false)
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return usagef("expected: setup claude|codex|grok")
	}
	host, ok := agentHosts[a.pos[0]]
	if !ok {
		return usagef("expected: setup claude|codex|grok")
	}
	scope := a.str("scope", "user")
	if scope != "user" && scope != "project" && scope != "local" {
		return usagef("--scope must be user, project or local")
	}
	if a.pos[0] == "grok" && scope == "local" {
		return usagef("--scope for grok: grok supports user and project")
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	mcpArgs := []string{"mcp"}
	cfg, err := configPath(a)
	if err != nil {
		return err
	}
	if a.has("config") {
		if cfg, err = filepath.Abs(cfg); err != nil {
			return err
		}
		mcpArgs = append(mcpArgs, "--config", cfg)
	}
	joined := "yes"
	if _, err := resolveIdentity(a); err != nil {
		joined = "not yet: run `peerpulse join CODE --relay URL` with an invite code from the relay owner"
	}
	result := map[string]any{"agent": host.label, "config": cfg, "joined": joined, "next": host.restart}
	path, lookErr := exec.LookPath(host.cli)
	if a.has("print") || lookErr != nil {
		if lookErr != nil && !a.has("print") {
			result["note"] = "The `" + host.cli + "` command was not found, so nothing was changed. Do this by hand:"
		}
		result["registered"] = false
		result["manual"] = host.manual(bin, mcpArgs)
		e.emit(result)
		return nil
	}
	cmd := exec.Command(path, host.add(bin, mcpArgs, scope)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		text := strings.TrimSpace(string(out))
		if len(text) > 400 {
			text = text[:400]
		}
		if strings.Contains(text, "already exists") {
			result["registered"], result["note"] = true, "PeerPulse was already registered with "+host.label+". The existing registration was not changed; "+
				"if it should use a different identity, remove it in that app first and run setup again."
			e.emit(result)
			return nil
		}
		return fail(fmt.Sprintf("`%s mcp add` failed: %s\nBy hand: %s", host.cli, text, host.manual(bin, mcpArgs)))
	}
	result["registered"] = true
	e.emit(result)
	return nil
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote makes s one word for a POSIX shell, single-quoting it unless every character is safe.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellJoin(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shellQuote(w)
	}
	return strings.Join(q, " ")
}
