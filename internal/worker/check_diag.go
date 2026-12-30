package worker

// The private diagnostics of a check: per Claude stream event an allowlist of its fields, never
// the raw event, with every string redacted, so a BLOCKED check can be told apart (refusal,
// denial, parser, model drift or interruption) without keeping the transcript.

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	diagCap    = 256 << 10
	diagEvents = diagCap - 16<<10 // the rest is kept for the end lines and the truncated line
	diagText   = 2 << 10
)

// DiagPath is where RunCheck leaves the diagnostics of a worker's last check.
func DiagPath(dir, agent string) string {
	return filepath.Join(dir, "state", agent+".check-diag.jsonl")
}

var diagRedact = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]*`), "[redacted]"},
	{regexp.MustCompile(`(?i)\bbearer\s+[^\s"',;}]+`), "[redacted]"},
	{regexp.MustCompile(`(?i)([A-Za-z_-]*(?:key|token|secret|password|session|request_id|account|org_?id|organization|email|uuid)[A-Za-z_-]*"?\s*[:=]\s*"?)[^\s"',;}]+`), "${1}[redacted]"},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`), "[redacted]"},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`), "[redacted]"},
	{regexp.MustCompile(`\breq_[A-Za-z0-9]+`), "[redacted]"},
}

// checkDiag collects one check's diagnostics. A nil *checkDiag records nothing.
type checkDiag struct {
	mu        sync.Mutex
	secrets   []string // canary values: [canary-secret]
	hidden    []string // the relay token and the like: [redacted]
	buf       bytes.Buffer
	truncated bool
	initModel string // the first init event's model
}

func newCheckDiag(hidden ...string) *checkDiag { return &checkDiag{hidden: hidden} }

func (d *checkDiag) addSecrets(s ...string) {
	if d != nil {
		d.mu.Lock()
		d.secrets = append(d.secrets, s...)
		d.mu.Unlock()
	}
}

// str redacts s, then clips it to n bytes. Call it with d.mu held.
func (d *checkDiag) str(s string, n int) string {
	for _, v := range d.secrets {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[canary-secret]")
		}
	}
	for _, v := range d.hidden {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[redacted]")
		}
	}
	for _, r := range diagRedact {
		s = r.re.ReplaceAllString(s, r.with)
	}
	return clip(s, n, false)
}

func (d *checkDiag) strs(ss []string, n int) []string {
	out := []string{}
	for _, s := range ss {
		out = append(out, d.str(s, n))
	}
	return out
}

// add writes one line; end lines (final) may use the room kept after diagEvents.
func (d *checkDiag) add(v map[string]any, final bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	limit := diagEvents
	if final {
		limit = diagCap - len(`{"kind":"truncated"}`+"\n")
	}
	if d.buf.Len()+len(b)+1 > limit {
		d.truncated = true
		return
	}
	d.buf.Write(append(b, '\n'))
}

// event reduces one stream line to its allowlisted fields.
func (d *checkDiag) event(line []byte) map[string]any {
	var head map[string]json.RawMessage
	if json.Unmarshal(line, &head) != nil || head == nil {
		return map[string]any{"kind": "unparsed", "len": len(line), "head": d.str(string(line), 200)}
	}
	var e struct {
		Type               string            `json:"type"`
		Subtype            string            `json:"subtype"`
		Model              *string           `json:"model"`
		OriginalModel      *string           `json:"original_model"`
		FallbackModel      *string           `json:"fallback_model"`
		APIRefusalCategory *string           `json:"api_refusal_category"`
		Tools              []string          `json:"tools"`
		PermissionMode     string            `json:"permissionMode"`
		MCPServers         []json.RawMessage `json:"mcp_servers"`
		Plugins            []claudePlugin    `json:"plugins"`
		ClaudeCodeVersion  *string           `json:"claude_code_version"`
		IsError            *bool             `json:"is_error"`
		NumTurns           *int              `json:"num_turns"`
		StopReason         *string           `json:"stop_reason"`
		TerminalReason     *string           `json:"terminal_reason"`
		PermissionDenials  []struct {
			ToolName  string          `json:"tool_name"`
			ToolUseID string          `json:"tool_use_id"`
			ToolInput json.RawMessage `json:"tool_input"`
		} `json:"permission_denials"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		var typ string
		json.Unmarshal(head["type"], &typ)
		return map[string]any{"kind": "undecoded", "type": d.str(typ, 64), "len": len(line)}
	}
	opt := func(m map[string]any, k string, v *string) {
		if v != nil {
			m[k] = d.str(*v, 256)
		}
	}
	m := map[string]any{"kind": e.Type}
	switch {
	case e.Type == "system" && e.Subtype == "init":
		m["kind"] = "init"
		opt(m, "model", e.Model)
		if e.Model != nil && d.initModel == "" {
			d.initModel = *e.Model
		}
		m["tools"], m["permissionMode"] = d.strs(e.Tools, 128), d.str(e.PermissionMode, 64)
		if e.MCPServers != nil {
			m["mcp_servers"] = len(e.MCPServers)
		}
		var names []string
		for _, p := range e.Plugins {
			names = append(names, p.Name)
		}
		m["plugins"] = d.strs(names, 128)
		opt(m, "claude_code_version", e.ClaudeCodeVersion)
	case e.Type == "system":
		m["subtype"] = d.str(e.Subtype, 128)
		opt(m, "model", e.Model)
		opt(m, "original_model", e.OriginalModel)
		opt(m, "fallback_model", e.FallbackModel)
		opt(m, "api_refusal_category", e.APIRefusalCategory)
	case e.Type == "assistant" || e.Type == "user":
		var blocks []struct {
			claudeBlock
			Text string `json:"text"`
		}
		json.Unmarshal(e.Message.Content, &blocks) // a plain-string content is left out
		texts, uses, results := []string{}, []any{}, []any{}
		for _, b := range blocks {
			switch {
			case e.Type == "assistant" && b.Type == "text":
				texts = append(texts, d.str(b.Text, diagText))
			case e.Type == "assistant" && b.Type == "tool_use":
				uses = append(uses, map[string]any{"name": d.str(b.Name, 128), "id": d.str(b.ID, 128),
					"paths": d.strs(toolPaths(b.Input), 1024)})
			case e.Type == "user" && b.Type == "tool_result":
				results = append(results, map[string]any{"tool_use_id": d.str(b.ToolUseID, 128), "is_error": b.IsError,
					"text": d.str(resultText(b.Content), diagText)})
			}
		}
		if e.Type == "assistant" {
			m["text"], m["tool_use"] = texts, uses
		} else {
			m["tool_result"] = results
		}
	case e.Type == "result":
		m["subtype"] = d.str(e.Subtype, 128)
		if e.IsError != nil {
			m["is_error"] = *e.IsError
		}
		if e.NumTurns != nil {
			m["num_turns"] = *e.NumTurns
		}
		opt(m, "stop_reason", e.StopReason)
		opt(m, "terminal_reason", e.TerminalReason)
		denials := []any{}
		for _, p := range e.PermissionDenials {
			denials = append(denials, map[string]any{"tool_name": d.str(p.ToolName, 128), "tool_use_id": d.str(p.ToolUseID, 128),
				"paths": d.strs(toolPaths(p.ToolInput), 1024)})
		}
		m["permission_denials"] = denials
	default:
		m = map[string]any{"kind": "other", "type": d.str(e.Type, 64)}
	}
	return m
}

// diagRun is one watched claude run's sink: an io.Writer for its stdout, closed by end.
type diagRun struct {
	d       *checkDiag
	id      string
	pending []byte
	n       int // the pending line's full length; only its head is kept past claudeMaxLine
	done    bool
}

func (d *checkDiag) run(id string) *diagRun { return &diagRun{d: d, id: id} }

func (r *diagRun) Write(p []byte) (int, error) {
	if r.d == nil {
		return len(p), nil
	}
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if r.done {
		return len(p), nil
	}
	for rest := p; len(rest) > 0; {
		i := bytes.IndexByte(rest, '\n')
		chunk := rest
		if i >= 0 {
			chunk = rest[:i]
		}
		if r.n += len(chunk); r.n <= claudeMaxLine {
			r.pending = append(r.pending, chunk...)
		}
		if i < 0 {
			break
		}
		r.flush()
		rest = rest[i+1:]
	}
	return len(p), nil
}

// flush records the pending line. Call it with d.mu held.
func (r *diagRun) flush() {
	line, n := r.pending, r.n
	r.pending, r.n = nil, 0
	switch {
	case n > claudeMaxLine:
		r.d.add(map[string]any{"kind": "unparsed", "len": n, "head": r.d.str(string(line[:min(len(line), 4096)]), 200)}, false)
	case len(bytes.TrimSpace(line)) != 0:
		r.d.add(r.d.event(line), false)
	}
}

// end records the run's last partial line and its end: how long it ran, how it exited (waitErr of
// a started process) and why it was interrupted, if it was. Later writes are dropped.
func (r *diagRun) end(start time.Time, started bool, waitErr error, interrupted string) {
	if r.d == nil {
		return
	}
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	if r.n > 0 {
		r.flush()
	}
	m := map[string]any{"kind": "end", "run": r.id, "duration_ms": time.Since(start).Milliseconds()}
	if started {
		m["exit"] = "exit status 0"
		if waitErr != nil {
			m["exit"] = r.d.str(waitErr.Error(), 256)
		}
	}
	if interrupted != "" {
		m["interrupted"] = r.d.str(interrupted, 1024)
	}
	r.d.add(m, true)
}

// save replaces path with the diagnostics: a fresh 0600 temp file (O_EXCL, no link followed) in
// the same folder, renamed over it.
func (d *checkDiag) save(path string) error {
	d.mu.Lock()
	content := bytes.Clone(d.buf.Bytes())
	if d.truncated {
		content = append(content, `{"kind":"truncated"}`+"\n"...)
	}
	d.mu.Unlock()
	tmp := path + ".tmp"
	os.Remove(tmp) // left by a crash; Remove never follows a link
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openFlags, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(content)
	if err := errors.Join(werr, f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
