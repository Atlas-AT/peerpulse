package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

func (h *harness) taskExpecting(id, file string) string {
	path := filepath.Join(h.dir, id+".json")
	os.WriteFile(path, []byte(`{"task_id":"`+id+`","scope":"Produce `+file+`.","allowed":["Write `+file+`."],
	 "not_allowed":["No real data."],"expected_files":["`+file+`"]}`), 0o600)
	return path
}

// answerStep claims rid as agent cfg and replies with one synthetic file.
func (h *harness) answerStep(cfg, name, rid, file, content string) {
	h.t.Helper()
	work := filepath.Join(h.dir, name)
	h.ok("claim", "--config", cfg, rid)
	os.WriteFile(filepath.Join(work, file), []byte(content), 0o600)
	h.ok("reply", "--config", cfg, rid, "--note", "Done", "--root", work, "--attach", file)
}

func TestSendThenEndToEnd(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob, jarvis := h.join("alice"), h.join("bob"), h.join("jarvis")
	sent := h.ok("send", "--config", alice, "--to", "bob", "--task", h.taskExpecting("p-one", "mid.txt"),
		"--then", "jarvis:"+h.taskExpecting("p-two", "final.txt"))
	steps := sent["steps"].([]any)
	if sent["pipeline"] == nil || len(steps) != 2 {
		t.Fatalf("send: %v", sent)
	}
	first, last := sent["id"].(string), steps[1].(map[string]any)["id"].(string)
	h.run(1, "claim", "--config", jarvis, last) // pending: not visible yet
	h.answerStep(bob, "bob", first, "mid.txt", "middle\n")
	in := filepath.Join(h.dir, "in")
	h.ok("claim", "--config", jarvis, last)
	h.ok("fetch", "--config", jarvis, last, "--kind", "inputs", "--out", in)
	if b, _ := os.ReadFile(filepath.Join(in, "mid.txt")); string(b) != "middle\n" {
		t.Fatalf("step 2 input: %q", b)
	}
	if _, err := os.Stat(filepath.Join(in, "previous-receipt.json")); err != nil {
		t.Fatal("no previous-receipt.json")
	}
	work := filepath.Join(h.dir, "jarvis")
	os.WriteFile(filepath.Join(work, "final.txt"), []byte("done\n"), 0o600)
	h.ok("reply", "--config", jarvis, last, "--note", "Done", "--root", work, "--attach", "final.txt")
	out := filepath.Join(h.dir, "out")
	h.ok("fetch", "--config", alice, last, "--out", out)
	if h.ok("verify", filepath.Join(out, ".taskparcel-receipt.json"), "--task-id", "p-two", "--root", out, "--require", "final.txt")["status"] != "verified" {
		t.Fatal("receipt did not verify")
	}
	if got := h.ok("pipeline", "--config", alice, sent["pipeline"].(string))["state"]; got != "answered" {
		t.Fatalf("pipeline state %v", got)
	}
}

func TestPipelineCommandShowsSteps(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	h.join("jarvis")
	sent := h.ok("send", "--config", alice, "--to", "bob", "--task", h.taskExpecting("s-one", "mid.txt"),
		"--then", "jarvis:"+h.taskExpecting("s-two", "final.txt"))
	pid := sent["pipeline"].(string)
	got := h.ok("pipeline", "--config", alice, pid)
	steps := got["steps"].([]any)
	if got["state"] != "running" || len(steps) != 2 || steps[0].(map[string]any)["state"] != "queued" ||
		steps[1].(map[string]any)["state"] != "pending" || steps[1].(map[string]any)["to"] != "jarvis" {
		t.Fatalf("pipeline: %v", got)
	}
	h.run(1, "pipeline", "--config", bob, pid) // not the requester
	h.run(1, "pipeline", "--config", alice, "nope")
	if c := h.ok("pipeline", "cancel", "--config", alice, pid); c["state"] != "cancelled" {
		t.Fatalf("cancel: %v", c)
	}
	h.run(1, "pipeline", "cancel", "--config", alice, pid) // already ended
}

func TestSendThenRefusals(t *testing.T) {
	h := start(t, relay.Options{})
	alice := h.join("alice")
	one, two := h.taskExpecting("r-one", "a.txt"), h.taskExpecting("r-two", "b.txt")
	base := []string{"send", "--config", alice, "--to", "bob", "--task", one, "--dry-run"}
	for _, bad := range []string{":" + two, "jarvis:", "jarvis", "jarvis:" + two + ":a.txt,", "jarvis:" + two + ":,a.txt",
		"jarvis:" + two + ":a:b", "Bad Name:" + two, "jarvis:" + filepath.Join(h.dir, "missing.json")} {
		if code := Run(append(base, "--then", bad), &strings.Builder{}, &strings.Builder{}); code == 0 {
			t.Errorf("--then %q accepted", bad)
		}
	}
	if code := Run(append(base[:len(base)-1], "--to", "jarvis", "--then", "jarvis:"+two), &strings.Builder{}, &strings.Builder{}); code == 0 {
		t.Error("--then with two peers accepted")
	}
	if code := Run(append(base, "--then", "jarvis:"+two), &strings.Builder{}, &strings.Builder{}); code != 0 {
		t.Error("valid --then refused")
	}
}

func TestProgressNeverQueued(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("pq-1"))["id"].(string)
	h.ok("claim", "--config", bob, rid)
	h.srv.Close()
	var out, errb strings.Builder
	if code := Run([]string{"progress", "--config", bob, rid, "still here"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "unreachable") {
		t.Fatalf("progress -> %d %q", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"release", "--config", bob, rid, "--attempt", "1"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "unreachable") {
		t.Fatalf("release -> %d %q", code, errb.String())
	}
	if n := h.queued(bob); n != 0 {
		t.Fatalf("outbox holds %v", n)
	}
}

func TestParseThenWindowsVolume(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive letters exist only on Windows")
	}
	peer, task, files, err := parseThen(`jarvis:C:\t\two.json:a.txt,b.txt`)
	if err != nil || peer != "jarvis" || task != `C:\t\two.json` || len(files) != 2 {
		t.Fatalf("got %q %q %v %v", peer, task, files, err)
	}
	for _, bad := range []string{`jarvis:C:`, `jarvis:C:\t.json:a:b`} {
		if _, _, _, err := parseThen(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
