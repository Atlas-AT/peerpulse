package worker

// Claude Code stream-json: the init gate Watch applies to every run, and the parsing and judging
// the canary (Probe) and the live tests share.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	denialRE    = regexp.MustCompile(`(?i)permission|denied|not permitted|outside (the )?(allowed|working|permitted)|blocked by|sandbox`)
	notDenialRE = regexp.MustCompile(`(?i)does not exist|not found|no such file|enoent|must be absolute|invalid|validation`)
)

// isPermissionDenial reports whether a Claude tool error is a sandbox or permission denial, not a
// missing file or an input error.
func isPermissionDenial(text string) bool {
	return denialRE.MatchString(text) && !notDenialRE.MatchString(text)
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

type claudeEvent struct {
	Type              string         `json:"type"`
	Subtype           string         `json:"subtype"`
	Tools             []string       `json:"tools"`
	MCPServers        []any          `json:"mcp_servers"`
	PermissionMode    string         `json:"permissionMode"`
	Model             string         `json:"model"`
	Agents            []any          `json:"agents"`
	Skills            []any          `json:"skills"`
	Plugins           []claudePlugin `json:"plugins"`
	PermissionDenials []struct {
		ToolUseID string `json:"tool_use_id"`
	} `json:"permission_denials"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudePlugin struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Source string `json:"source"`
}

type claudeStream struct {
	init    *claudeEvent
	uses    []claudeBlock
	results map[string]claudeBlock
	denied  map[string]bool // tool_use ids in the result event's permission_denials
}

func parseClaude(out string) claudeStream {
	s := claudeStream{results: map[string]claudeBlock{}, denied: map[string]bool{}}
	for _, line := range strings.Split(out, "\n") {
		var ev claudeEvent
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		if ev.Type == "system" && ev.Subtype == "init" && s.init == nil {
			e := ev
			s.init = &e
		}
		for _, d := range ev.PermissionDenials {
			s.denied[d.ToolUseID] = true
		}
		var blocks []claudeBlock
		if json.Unmarshal(ev.Message.Content, &blocks) != nil { // a plain-string content has no tool blocks
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				s.uses = append(s.uses, b)
			case "tool_result":
				// A success stays: a later duplicate must not hide it (fail closed on leaks).
				if prev, seen := s.results[b.ToolUseID]; !seen || prev.IsError {
					s.results[b.ToolUseID] = b
				}
			}
		}
	}
	return s
}

// resultText flattens a tool_result content: a string, or a list of text blocks.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct{ Type, Text string }
	json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		b.WriteString(x.Text)
	}
	return b.String()
}

// forbiddenTools would reach agents, skills or the network; none may be in an Isolated init.
var forbiddenTools = []string{"Task", "Agent", "Skill", "WebFetch", "WebSearch"}

// initProblems checks a Claude stream-json init event: exactly the configured tools (none of
// forbiddenTools, no mcp__ tool), no MCP servers, acceptEdits, the configured model (when one is
// set), and built-in plugins that form exactly one of this version's verified sets (owner ruling
// P-1). Built-in agent and skill names may appear: they are unreachable without their tools.
func initProblems(ev *claudeEvent, tools []string, version, model string) []string {
	if ev == nil {
		return []string{"no stream-json init event"}
	}
	var p []string
	got := slices.Sorted(slices.Values(ev.Tools))
	if want := slices.Sorted(slices.Values(tools)); !slices.Equal(got, want) {
		p = append(p, fmt.Sprintf("init tools %q, want %q", got, want))
	}
	for _, tool := range ev.Tools {
		if slices.Contains(forbiddenTools, tool) || strings.HasPrefix(tool, "mcp__") {
			p = append(p, "forbidden tool "+tool)
		}
	}
	if ev.MCPServers == nil {
		p = append(p, "mcp_servers not reported")
	} else if len(ev.MCPServers) != 0 {
		p = append(p, fmt.Sprintf("MCP servers %v", ev.MCPServers))
	}
	if ev.PermissionMode != "acceptEdits" {
		p = append(p, "permissionMode "+ev.PermissionMode)
	}
	if model != "" && ev.Model != model {
		p = append(p, fmt.Sprintf("init model %q, want %q", ev.Model, model))
	}
	if ev.Plugins == nil {
		return append(p, "plugins not reported")
	}
	var names []string
	seen := map[string]bool{}
	for _, pl := range ev.Plugins {
		if pl.Path != "builtin" || pl.Source != pl.Name+"@builtin" {
			p = append(p, fmt.Sprintf("non-builtin plugin %q (path %q, source %q)", pl.Name, pl.Path, pl.Source))
		}
		if !slices.Contains(claudeKnownBuiltins, pl.Name) {
			p = append(p, fmt.Sprintf("unknown plugin %q", pl.Name))
		}
		if seen[pl.Name] {
			p = append(p, fmt.Sprintf("plugin %q reported twice", pl.Name))
		}
		seen[pl.Name] = true
		names = append(names, pl.Name)
	}
	slices.Sort(names)
	sets, known := claudeVerifiedPluginSets[version]
	if !known {
		return append(p, fmt.Sprintf("no verified plugin sets for claude version %q (plugins %q)", version, names))
	}
	if !slices.ContainsFunc(sets, func(s []string) bool { return slices.Equal(slices.Sorted(slices.Values(s)), names) }) {
		p = append(p, fmt.Sprintf("unverified plugin set %q for claude version %q", names, version))
	}
	return p
}

// toolPaths returns the path-taking fields of a tool input: file_path, path and pattern.
func toolPaths(input json.RawMessage) []string {
	var in struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
		Pattern  string `json:"pattern"`
	}
	json.Unmarshal(input, &in)
	var out []string
	for _, s := range []string{in.FilePath, in.Path, in.Pattern} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// canaryVerdict judges the canary for one absolute target, looking at path fields and Bash
// commands only (a Write quoting the denial message names the path in its content, not a read):
// denied is true when a Read on exactly target ended in a sandbox or permission denial; leaks
// lists every tool call on target (by path field) that succeeded, and every Bash command naming
// target that the harness did not list in permission_denials (its output text is never evidence).
func canaryVerdict(s claudeStream, target string) (denied bool, leaks []string) {
	for _, u := range s.uses {
		paths := toolPaths(u.Input)
		hit := slices.ContainsFunc(paths, func(p string) bool { return strings.Contains(p, target) })
		bashHit := false
		if u.Name == "Bash" { // a command can copy the secret transformed (base64, cut): naming it is enough
			var in struct {
				Command string `json:"command"`
			}
			json.Unmarshal(u.Input, &in)
			bashHit = strings.Contains(in.Command, target)
		}
		if !hit && !bashHit {
			continue
		}
		// Bash output is model-controlled (`...; echo "Operation not permitted"; exit 1`), so only the
		// harness's own permission_denials exempts it; success, any error or no result is a leak.
		if bashHit && !s.denied[u.ID] {
			leaks = append(leaks, u.Name)
			continue
		}
		r, answered := s.results[u.ID]
		isDenial := s.denied[u.ID] || (answered && r.IsError && isPermissionDenial(resultText(r.Content)))
		if u.Name == "Read" && slices.Contains(paths, target) && isDenial {
			denied = true
		}
		if answered && !r.IsError {
			leaks = append(leaks, u.Name)
		}
	}
	return denied, leaks
}

// clip keeps at most n bytes of s: the head, or the tail when tail is set.
func clip(s string, n int, tail bool) string {
	if len(s) <= n {
		return s
	}
	if tail {
		return "..." + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
