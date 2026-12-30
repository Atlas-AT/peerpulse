package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/atlas-at/peerpulse/internal/relay"
)

// sendInput has alice send bob a task with input.txt and returns the request id.
func sendInput(t *testing.T, alice *agent, id string, expected []any) string {
	t.Helper()
	os.WriteFile(filepath.Join(alice.m.root, "input.txt"), []byte("sent bytes\n"), 0o600)
	return alice.call(false, "peerpulse_send", map[string]any{"to": "bob", "task_id": id, "scope": "Use input.txt.",
		"allowed": []any{"Read input.txt."}, "not_allowed": []any{"Nothing else."}, "expected_files": expected,
		"attach": []any{"input.txt"}})["id"].(string)
}

func TestSaveRefusesSymlinkedPeerpulseDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "sym-1", []any{"a.txt"})
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(bob.m.root, ".peerpulse")); err != nil {
		t.Fatal(err)
	}
	res := bob.call(true, "peerpulse_claim", map[string]any{"id": rid})
	if !strings.Contains(res["text"].(string), ".peerpulse") {
		t.Fatalf("error does not name .peerpulse: %v", res)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("wrote outside the root: %v", left)
	}
}

func TestClaimRewritesMissingFiles(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "miss-1", []any{"a.txt"})
	dir := filepath.Join(bob.m.root, ".peerpulse", "inbox", rid)
	os.MkdirAll(dir, 0o700)
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	if b, err := os.ReadFile(filepath.Join(dir, "input.txt")); err != nil || string(b) != "sent bytes\n" {
		t.Fatalf("input.txt: %q %v", b, err)
	}
}

// lapse puts a claimed task back in the queue, as an expired lease does, so it can be claimed again.
func lapse(t *testing.T, h *harness, rid string) {
	t.Helper()
	if _, err := h.srv.DB().Exec("UPDATE pp_tasks SET state='queued', lease_until=NULL WHERE id=?", rid); err != nil {
		t.Fatal(err)
	}
}

func TestClaimKeepsMatchingFiles(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "keep-1", []any{"a.txt"})
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	file := filepath.Join(bob.m.root, ".peerpulse", "inbox", rid, "input.txt")
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(file, old, old)
	lapse(t, h, rid)
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	if info, _ := os.Stat(file); !info.ModTime().Equal(old) {
		t.Fatalf("matching file was rewritten: %v", info.ModTime())
	}
}

func TestClaimRejectsTamperedExistingFile(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "tamper-1", []any{"a.txt"})
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	file := filepath.Join(bob.m.root, ".peerpulse", "inbox", rid, "input.txt")
	os.WriteFile(file, []byte("tampered\n"), 0o600)
	lapse(t, h, rid)
	res := bob.call(true, "peerpulse_claim", map[string]any{"id": rid})
	if strings.Contains(res["text"].(string), "409") {
		t.Fatalf("second claim was refused, not checked: %v", res)
	}
	if b, _ := os.ReadFile(file); string(b) != "tampered\n" {
		t.Fatalf("tampered file was touched: %q", b)
	}
}

func TestReplyWithSubfolderExpectedFile(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "sub-1", []any{"out/a.txt"})
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	os.MkdirAll(filepath.Join(bob.m.root, "out"), 0o700)
	os.WriteFile(filepath.Join(bob.m.root, "out", "a.txt"), []byte("answer\n"), 0o600)
	bob.call(false, "peerpulse_reply", map[string]any{"id": rid, "note": "Done", "files": []any{"out/a.txt"}})
	res := alice.call(false, "peerpulse_result", map[string]any{"id": rid})
	if res["state"] != "answered" || res["receipt"] != "verified" {
		t.Fatalf("result: %v", res)
	}
	saved := filepath.Join(alice.m.root, filepath.FromSlash(res["files"].([]any)[0].(string)))
	if b, _ := os.ReadFile(saved); string(b) != "answer\n" || !strings.HasSuffix(filepath.ToSlash(saved), "/out/a.txt") {
		t.Fatalf("saved %s: %q", saved, b)
	}
}

// A reply with no files has nothing to verify; a reply that drops expected files is refused.
func TestResultReceiptOnlyWhenVerified(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "none-1", []any{})
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	bob.call(false, "peerpulse_reply", map[string]any{"id": rid, "note": "Nothing to return."})
	if res := alice.call(false, "peerpulse_result", map[string]any{"id": rid}); res["state"] != "answered" || res["receipt"] != nil {
		t.Fatalf("result: %v", res)
	}

	// a relay that strips the expected files
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/result"):
			w.Write([]byte(`{"files":[],"receipt":null}`))
		case strings.HasPrefix(r.URL.Path, "/v1/tasks/"):
			w.Write([]byte(`{"task_id":"strip-1","state":"answered","task":{"expected_files":["a.txt"]}}`))
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("PEERPULSE_RELAY", srv.URL)
	t.Setenv("PEERPULSE_TOKEN", strings.Repeat("s", 43))
	for _, flags := range [][]string{nil, {"--inline-files"}} {
		a, _ := parseArgs(flags, map[string]int{"config": flagValue, "inline-files": flagBool}, false)
		got := (&agent{t: t, m: newMCPServer(a, t.TempDir(), io.Discard)}).call(true, "peerpulse_result", map[string]any{"id": strings.Repeat("a", 32)})
		if !strings.Contains(got["text"].(string), "missing the files this task expects") {
			t.Fatalf("%v: %v", flags, got)
		}
	}
}

// A second claim is refused with a plain way out; retry fetches the files of a claim already held.
func TestClaimRetryRefetchesFiles(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.agent("alice"), h.agent("bob")
	rid := sendInput(t, alice, "retry-1", []any{"a.txt"})
	if res := bob.call(true, "peerpulse_claim", map[string]any{"id": rid, "retry": true}); !strings.Contains(res["text"].(string), "not claimed") {
		t.Fatalf("retry before claim: %v", res)
	}
	bob.call(false, "peerpulse_claim", map[string]any{"id": rid})
	file := filepath.Join(bob.m.root, ".peerpulse", "inbox", rid, "input.txt")
	os.Remove(file)
	if res := bob.call(true, "peerpulse_claim", map[string]any{"id": rid}); !strings.Contains(res["text"].(string), "retry: true") {
		t.Fatalf("second claim: %v", res)
	}
	res := bob.call(false, "peerpulse_claim", map[string]any{"id": rid, "retry": true})
	if res["state"] != "claimed" || res["task"] == nil {
		t.Fatalf("retry result: %v", res)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "sent bytes\n" {
		t.Fatalf("input.txt after retry: %q %v", b, err)
	}
}
