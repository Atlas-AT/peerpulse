package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

// agent is one MCP server instance, called the way an agent host calls it.
type agent struct {
	t *testing.T
	m *mcpServer
	n int
}

func (h *harness) agent(name string) *agent {
	cfg := h.join(name)
	root := filepath.Join(h.dir, name, "work")
	os.Mkdir(root, 0o700)
	return &agent{t: h.t, m: &mcpServer{c: &Client{resolve: fileIdentity(cfg)}, root: root}}
}

func (a *agent) rpc(method string, params map[string]any) map[string]any {
	a.t.Helper()
	a.n++
	var out bytes.Buffer
	a.m.message(p.Encode(map[string]any{"jsonrpc": "2.0", "id": a.n, "method": method, "params": params}), &out)
	var msg map[string]any
	if err := json.Unmarshal(out.Bytes(), &msg); err != nil || msg["error"] != nil {
		a.t.Fatalf("%s: %s", method, out.String())
	}
	return msg["result"].(map[string]any)
}

func (a *agent) call(wantError bool, name string, args map[string]any) map[string]any {
	a.t.Helper()
	res := a.rpc("tools/call", map[string]any{"name": name, "arguments": args})
	body := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] != wantError {
		a.t.Fatalf("%s isError=%v: %s", name, res["isError"], body)
	}
	var out map[string]any
	json.Unmarshal([]byte(body), &out)
	if out == nil {
		out = map[string]any{"text": body}
	}
	return out
}

func TestMCPRoundTrip(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")

	init := alice.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if init["protocolVersion"] != "2025-06-18" {
		t.Fatalf("version negotiation: %v", init)
	}
	listed := alice.rpc("tools/list", nil)["tools"].([]any)
	if len(listed) != len(tools) {
		t.Fatalf("%d tools listed", len(listed))
	}
	for _, item := range listed {
		schema := item.(map[string]any)["inputSchema"].(map[string]any)
		if schema["type"] != "object" || len(item.(map[string]any)["description"].(string)) < 20 {
			t.Fatalf("tool is missing a schema or description: %v", item)
		}
	}
	if n := len(alice.call(false, "peerpulse_status", nil)["agents"].([]any)); n != 2 {
		t.Fatalf("roster has %d agents", n)
	}

	os.WriteFile(filepath.Join(alice.m.root, "input.txt"), []byte("PeerPulse synthetic brief.\n"), 0o600)
	send := map[string]any{"to": []any{"bob"}, "task_id": "mcp-001", "scope": "Summarize input.txt into summary.txt.",
		"allowed": []any{"Read input.txt. Write summary.txt."}, "not_allowed": []any{"No real data."},
		"expected_files": []any{"out/summary.txt"}, "attach": []any{"input.txt"}}
	rid := alice.call(false, "peerpulse_send", send)["id"].(string)
	alice.call(true, "peerpulse_send", map[string]any{"to": "bob", "task_id": "x", "scope": "s", "allowed": []any{"a"},
		"not_allowed": []any{"n"}, "expected_files": []any{}, "attach": []any{"../../bob/agent.json"}}) // outside the folder
	alice.call(true, "peerpulse_send", map[string]any{"to": "bob"}) // missing fields
	alice.call(true, "peerpulse_claim", map[string]any{"id": rid})  // wrong role

	if got := bob.call(false, "peerpulse_check", map[string]any{"wait": 2})["tasks"].([]any); len(got) != 1 {
		t.Fatalf("bob saw %d tasks", len(got))
	}
	claimed := bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	input := filepath.Join(bob.m.root, filepath.FromSlash(claimed["input_files"].([]any)[0].(string)))
	if b, _ := os.ReadFile(input); string(b) != "PeerPulse synthetic brief.\n" || claimed["task"] == nil {
		t.Fatalf("claim did not deliver the contract and input: %v", claimed)
	}
	bob.call(false, "peerpulse_progress", map[string]any{"id": rid, "note": "halfway"})
	bob.call(false, "peerpulse_reply", map[string]any{"id": rid, "status": "needs_input", "note": "Which tone?"})
	if st := alice.call(false, "peerpulse_result", map[string]any{"id": rid}); st["state"] != "needs_input" || st["next"] == nil {
		t.Fatalf("question not shown to the sender: %v", st)
	}
	alice.call(false, "peerpulse_answer", map[string]any{"id": rid, "answer": "Plain."})
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	os.MkdirAll(filepath.Join(bob.m.root, "out"), 0o700)
	os.WriteFile(filepath.Join(bob.m.root, "out", "summary.txt"), []byte("A synthetic brief.\n"), 0o600)
	bob.call(true, "peerpulse_reply", map[string]any{"id": rid, "note": "Done"}) // expected file missing
	bob.call(false, "peerpulse_reply", map[string]any{"id": rid, "note": "Done", "files": []any{"out/summary.txt"}})

	if got := alice.call(false, "peerpulse_check", nil)["replies"].([]any); len(got) != 1 {
		t.Fatalf("alice saw %d replies", len(got))
	}
	result := alice.call(false, "peerpulse_result", map[string]any{"id": rid})
	saved := filepath.Join(alice.m.root, filepath.FromSlash(result["files"].([]any)[0].(string)))
	if b, _ := os.ReadFile(saved); string(b) != "A synthetic brief.\n" || result["receipt"] != "verified" || result["note"] != "Done" {
		t.Fatalf("result: %v", result)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(saved)), p.ReceiptName)); err != nil {
		t.Fatal("receipt was not saved")
	}
	if got := alice.call(false, "peerpulse_check", nil)["replies"].([]any); len(got) != 0 {
		t.Fatal("fetching the result did not mark the reply as seen")
	}
	alice.call(false, "peerpulse_result", map[string]any{"id": rid}) // repeatable, nothing overwritten
}

func TestMCPBeforeJoining(t *testing.T) {
	a := &agent{t: t, m: &mcpServer{c: &Client{resolve: fileIdentity(filepath.Join(t.TempDir(), "none.json"))}, root: t.TempDir()}}
	if n := len(a.rpc("tools/list", nil)["tools"].([]any)); n == 0 {
		t.Fatal("tools must list before the agent has joined")
	}
	if msg := a.call(true, "peerpulse_check", nil)["text"].(string); !strings.Contains(msg, "peerpulse join") {
		t.Fatalf("unhelpful message: %s", msg)
	}
	a.m.readOnly = true
	for _, item := range a.rpc("tools/list", nil)["tools"].([]any) {
		if name := item.(map[string]any)["name"]; name != "peerpulse_status" && name != "peerpulse_check" && name != "peerpulse_task" && name != "peerpulse_pipeline" {
			t.Fatalf("read-only mode offers %v", name)
		}
	}
	var out bytes.Buffer
	a.m.message([]byte(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"peerpulse_send","arguments":{}}}`), &out)
	if !strings.Contains(out.String(), "-32602") {
		t.Fatalf("read-only mode ran a write tool: %s", out.String())
	}
	out.Reset()
	a.m.message([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), &out)
	if out.Len() != 0 {
		t.Fatal("a notification must get no answer")
	}
	a.m.message([]byte(`{"jsonrpc":"2.0","id":7,"method":"resources/list"}`), &out)
	if !strings.Contains(out.String(), "-32601") {
		t.Fatalf("unknown method: %s", out.String())
	}
}

// A hosted agent behind a tunnel shares no disk with the server: contents travel in the calls.
func TestMCPInlineFilesWriteNothingToDisk(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	alice.m.inline = true
	for _, item := range alice.rpc("tools/list", nil)["tools"].([]any) {
		tool := item.(map[string]any)
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		if tool["name"] == "peerpulse_send" && (props["attach"] != nil || props["files"] == nil) {
			t.Fatalf("inline send schema: %v", props)
		}
	}
	task := map[string]any{"to": "bob", "task_id": "inline-1", "scope": "Echo input.txt as echo.txt.",
		"allowed": []any{"Read input.txt."}, "not_allowed": []any{"Nothing else."}, "expected_files": []any{"echo.txt"}}
	bad := map[string]any{"files": []any{map[string]any{"name": "../x", "text": "no"}}}
	for k, v := range task {
		bad[k] = v
	}
	alice.call(true, "peerpulse_send", bad)
	task["files"] = []any{map[string]any{"name": "input.txt", "text": "synthetic \u00e9\n"}}
	rid := alice.call(false, "peerpulse_send", task)["id"].(string)

	claimed := bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	input, _ := os.ReadFile(filepath.Join(bob.m.root, filepath.FromSlash(claimed["input_files"].([]any)[0].(string))))
	os.WriteFile(filepath.Join(bob.m.root, "echo.txt"), input, 0o600)
	bob.call(false, "peerpulse_reply", map[string]any{"id": rid, "note": "Echoed", "files": []any{"echo.txt"}})

	result := alice.call(false, "peerpulse_result", map[string]any{"id": rid})
	file := result["files"].([]any)[0].(map[string]any)
	if file["name"] != "echo.txt" || file["text"] != "synthetic \u00e9\n" || result["receipt"] != "verified" {
		t.Fatalf("inline result: %v", result)
	}
	if left, _ := os.ReadDir(alice.m.root); len(left) != 0 {
		t.Fatalf("inline mode wrote to disk: %v", left)
	}

	// And the other direction: the hosted agent receives a file and answers inline.
	os.WriteFile(filepath.Join(bob.m.root, "q.txt"), []byte("ping\n"), 0o600)
	back := bob.call(false, "peerpulse_send", map[string]any{"to": "alice", "task_id": "inline-2", "scope": "Answer q.txt in a.txt.",
		"allowed": []any{"Read q.txt."}, "not_allowed": []any{"Nothing else."}, "expected_files": []any{"a.txt"}, "attach": []any{"q.txt"}})["id"].(string)
	got := alice.call(false, "peerpulse_claim", map[string]any{"id": back})["input_files"].([]any)[0].(map[string]any)
	if got["text"] != "ping\n" {
		t.Fatalf("inline claim: %v", got)
	}
	alice.call(true, "peerpulse_reply", map[string]any{"id": back, "note": "x", "files": []any{map[string]any{"name": "a.txt"}}})
	alice.call(false, "peerpulse_reply", map[string]any{"id": back, "note": "pong", "files": []any{map[string]any{"name": "a.txt", "base64": "cG9uZwo="}}})
	if st := bob.call(false, "peerpulse_result", map[string]any{"id": back}); st["receipt"] != "verified" {
		t.Fatalf("reply from the inline agent: %v", st)
	}
	if left, _ := os.ReadDir(alice.m.root); len(left) != 0 {
		t.Fatalf("inline mode wrote to disk: %v", left)
	}
}

func fileIdentity(cfg string) func() (*identity, error) {
	return func() (*identity, error) {
		return resolveIdentity(&parsed{opts: map[string][]string{"config": {cfg}}})
	}
}

func TestMCPSendThen(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	h.agent("jarvis")
	task := func(id, file string) map[string]any {
		return map[string]any{"task_id": id, "scope": "Make " + file + ".", "allowed": []any{"Write it."},
			"not_allowed": []any{"No real data."}, "expected_files": []any{file}}
	}
	send := map[string]any{"to": []any{"bob"}, "task_id": "m-one", "scope": "Make mid.txt.", "allowed": []any{"Write it."},
		"not_allowed": []any{"No real data."}, "expected_files": []any{"mid.txt"},
		"then": []any{map[string]any{"to": "jarvis", "task": task("m-two", "final.txt")}}}
	bad := map[string]any{"to": []any{"bob", "jarvis"}, "task_id": "m-x", "scope": "s", "allowed": []any{"a"},
		"not_allowed": []any{"n"}, "expected_files": []any{"a.txt"}, "then": send["then"]}
	alice.call(true, "peerpulse_send", bad) // group + then
	for _, then := range []any{[]any{}, []any{map[string]any{"to": "jarvis"}}, []any{map[string]any{"to": "jarvis", "task": task("m-two", "f"), "x": 1}}} {
		alice.call(true, "peerpulse_send", map[string]any{"to": "bob", "task_id": "m-y", "scope": "s", "allowed": []any{"a"},
			"not_allowed": []any{"n"}, "expected_files": []any{"a.txt"}, "then": then})
	}
	sent := alice.call(false, "peerpulse_send", send)
	pid, _ := sent["pipeline"].(string)
	if pid == "" || len(sent["steps"].([]any)) != 2 {
		t.Fatalf("send: %v", sent)
	}
	got := alice.call(false, "peerpulse_pipeline", map[string]any{"id": pid})
	if got["state"] != "running" || len(got["steps"].([]any)) != 2 {
		t.Fatalf("pipeline: %v", got)
	}
	alice.call(true, "peerpulse_pipeline", map[string]any{"id": "nope"})
	bob.call(true, "peerpulse_pipeline", map[string]any{"id": pid}) // not the requester
	for _, tl := range alice.rpc("tools/list", nil)["tools"].([]any) {
		ann := tl.(map[string]any)["annotations"].(map[string]any)
		if tl.(map[string]any)["name"] == "peerpulse_pipeline" && ann["readOnlyHint"] != true {
			t.Fatal("peerpulse_pipeline is not read-only")
		}
	}
}
