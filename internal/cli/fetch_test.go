package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

// sentReply sends a task from alice to bob and has bob answer it; files are attached when given.
func sentReply(t *testing.T, h *harness, expected string, attach ...string) (alice, rid string) {
	t.Helper()
	alice, bob := h.join("alice"), h.join("bob")
	task := filepath.Join(h.dir, "t.json")
	os.WriteFile(task, []byte(`{"task_id":"note-001","scope":"Say ok.","allowed":["Reply."],"not_allowed":["Nothing else."],"expected_files":`+expected+`}`), 0o600)
	rid = h.ok("send", "--config", alice, "--to", "bob", "--task", task)["id"].(string)
	h.ok("claim", "--config", bob, rid)
	work := filepath.Join(h.dir, "bob")
	args := []string{"reply", "--config", bob, rid, "--note", "ok", "--root", work}
	for _, f := range attach {
		os.WriteFile(filepath.Join(work, f), []byte("data\n"), 0o600)
		args = append(args, "--attach", f)
	}
	h.ok(args...)
	return alice, rid
}

func TestFetchNoteOnlyReply(t *testing.T) {
	h := start(t, relay.Options{})
	alice, rid := sentReply(t, h, `[]`)
	out := filepath.Join(h.dir, "out")
	got := h.ok("fetch", "--config", alice, rid, "--out", out)
	if got["verified_task_id"] != nil || got["receipt"] != nil {
		t.Fatalf("unexpected output: %v", got)
	}
	h.ok("fetch", "--config", alice, rid, "--out", out) // existing empty directory is accepted
}

func TestFetchRefusesNonEmptyDirectory(t *testing.T) {
	h := start(t, relay.Options{})
	alice, rid := sentReply(t, h, `["a.txt"]`, "a.txt")
	out := filepath.Join(h.dir, "out")
	os.Mkdir(out, 0o700)
	os.WriteFile(filepath.Join(out, "keep"), []byte("x"), 0o600)
	h.run(1, "fetch", "--config", alice, rid, "--out", out)
	if b, _ := os.ReadFile(filepath.Join(out, "keep")); string(b) != "x" {
		t.Fatal("existing data was touched")
	}
}

func TestFetchChecksCallersTaskID(t *testing.T) {
	h := start(t, relay.Options{})
	alice, rid := sentReply(t, h, `["a.txt"]`, "a.txt")
	out := filepath.Join(h.dir, "out")
	var o, e bytes.Buffer
	if code := Run([]string{"fetch", "--config", alice, rid, "--out", out, "--task-id", "some-other-id"}, &o, &e); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if !strings.Contains(e.String(), "some-other-id") || !strings.Contains(e.String(), "note-001") {
		t.Fatalf("stderr should name both IDs: %s", e.String())
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("output directory was created on a mismatch")
	}
	h.ok("fetch", "--config", alice, rid, "--out", out, "--task-id", "note-001")
}

func TestFetchUsesRelayTaskRecordNotReceipt(t *testing.T) {
	h := start(t, relay.Options{})
	alice, rid := sentReply(t, h, `["a.txt"]`, "a.txt")
	out := filepath.Join(h.dir, "out")
	got := h.ok("fetch", "--config", alice, rid, "--out", out)
	if got["verified_task_id"] != "note-001" {
		t.Fatalf("verified_task_id = %v", got["verified_task_id"])
	}
	if _, err := os.Stat(filepath.Join(out, ".taskparcel-receipt.json")); err != nil {
		t.Fatal("receipt not written")
	}
}

// The harness cannot strip files in transit, so the decision is tested directly.
func TestExpectsFiles(t *testing.T) {
	rec := func(files []any) map[string]any {
		return map[string]any{"task": map[string]any{"expected_files": files}}
	}
	if !expectsFiles(rec([]any{"a.txt"})) || expectsFiles(rec([]any{})) || expectsFiles(map[string]any{}) {
		t.Fatal("expectsFiles decided wrongly")
	}
}
