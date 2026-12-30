package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atlas-at/peerpulse/internal/relay"
)

// harness runs a real relay on loopback and drives it through the CLI. Synthetic data only.
type harness struct {
	t    *testing.T
	dir  string
	db   string
	url  string
	srv  *relay.Server
	opts relay.Options
}

func start(t *testing.T, opts relay.Options) *harness {
	t.Helper()
	dir := t.TempDir()
	srv, err := relay.Listen(filepath.Join(dir, "relay.sqlite3"), 0, opts)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	h := &harness{t, dir, filepath.Join(dir, "relay.sqlite3"), "http://127.0.0.1:" + strconv.Itoa(srv.Port()), srv, opts}
	t.Cleanup(func() { h.srv.Close() })
	return h
}

// restart brings the relay back on the same port and database after srv.Close.
func (h *harness) restart() {
	h.t.Helper()
	srv, err := relay.Listen(h.db, h.srv.Port(), h.opts)
	if err != nil {
		h.t.Fatal(err)
	}
	go srv.Serve()
	h.srv = srv
}

func (h *harness) run(want int, args ...string) map[string]any {
	h.t.Helper()
	var out, errb bytes.Buffer
	if code := Run(args, &out, &errb); code != want {
		h.t.Fatalf("peerpulse %s -> %d (want %d): %s", strings.Join(args, " "), code, want, errb.String())
	}
	var v map[string]any
	json.Unmarshal(out.Bytes(), &v)
	return v
}

func (h *harness) ok(args ...string) map[string]any { h.t.Helper(); return h.run(0, args...) }

func (h *harness) join(name string) string {
	h.t.Helper()
	code := h.ok("admin", "--db", h.db, "invite", name)["code"].(string)
	home := filepath.Join(h.dir, name)
	os.Mkdir(home, 0o700)
	cfg := filepath.Join(home, "agent.json")
	if got := h.ok("join", code, "--relay", h.url, "--out", cfg)["agent"]; got != name {
		h.t.Fatalf("joined as %v", got)
	}
	if info, _ := os.Stat(cfg); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		h.t.Fatalf("config mode %v", info.Mode())
	}
	return cfg
}

func (h *harness) task(id string) string {
	path := filepath.Join(h.dir, id+".json")
	os.WriteFile(path, []byte(`{"task_id":"`+id+`","scope":"Summarize input.txt into summary.txt.",
	 "allowed":["Read input.txt. Write summary.txt."],"not_allowed":["No real data or publishing."],
	 "expected_files":["summary.txt"]}`), 0o600)
	return path
}

func TestRoundTripWithReceipt(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	os.WriteFile(filepath.Join(h.dir, "alice", "input.txt"), []byte("PeerPulse synthetic brief.\n"), 0o600)
	send := []string{"send", "--config", alice, "--to", "bob", "--task", h.task("brief-001"),
		"--root", filepath.Join(h.dir, "alice"), "--attach", "input.txt"}
	sent := h.ok(send...)
	rid := sent["id"].(string)
	if again := h.ok(send...); again["id"] != rid || again["reused"] != true {
		t.Fatalf("retry was not idempotent: %v", again)
	}
	if got := h.ok("wait", "--config", bob, "--timeout", "5")["tasks"].([]any); len(got) != 1 {
		t.Fatalf("bob saw %d tasks", len(got))
	}
	in := filepath.Join(h.dir, "in")
	h.run(1, "fetch", "--config", bob, rid, "--kind", "inputs", "--out", in) // not claimed yet
	h.run(1, "claim", "--config", alice, rid)                                // wrong role
	h.ok("claim", "--config", bob, rid)
	h.ok("fetch", "--config", bob, rid, "--kind", "inputs", "--out", in)
	if b, _ := os.ReadFile(filepath.Join(in, "input.txt")); string(b) != "PeerPulse synthetic brief.\n" {
		t.Fatalf("input bytes changed: %q", b)
	}
	h.ok("progress", "--config", bob, rid, "halfway")
	work := filepath.Join(h.dir, "bob")
	os.WriteFile(filepath.Join(work, "summary.txt"), []byte("A synthetic brief.\n"), 0o600)
	h.run(1, "reply", "--config", bob, rid, "--note", "Done") // expected file missing
	h.ok("reply", "--config", bob, rid, "--note", "Done", "--root", work, "--attach", "summary.txt")
	if got := h.ok("wait", "--config", alice, "--timeout", "5")["replies"].([]any); len(got) != 1 {
		t.Fatalf("alice saw %d replies", len(got))
	}
	out := filepath.Join(h.dir, "out")
	h.ok("fetch", "--config", alice, rid, "--out", out)
	verify := []string{"verify", filepath.Join(out, ".taskparcel-receipt.json"), "--task-id", "brief-001",
		"--root", out, "--require", "summary.txt"}
	if h.ok(verify...)["status"] != "verified" {
		t.Fatal("receipt did not verify")
	}
	os.WriteFile(filepath.Join(out, "summary.txt"), []byte("Tampered.\n"), 0o600)
	h.run(1, verify...)
	h.ok("ack", "--config", alice, rid)
	h.run(2, "wait", "--config", alice, "--timeout", "0")
	events := h.ok("history", "--config", alice, "--request", rid)["events"].([]any)
	raw, _ := json.Marshal(events)
	if len(events) < 4 || bytes.Contains(raw, []byte("Summarize")) || bytes.Contains(raw, []byte("halfway")) {
		t.Fatalf("history is missing events or leaks text: %s", raw)
	}
}

func TestInvitesAndRemoval(t *testing.T) {
	h := start(t, relay.Options{})
	code := h.ok("admin", "--db", h.db, "invite", "alice")["code"].(string)
	h.ok("join", code, "--relay", h.url, "--out", filepath.Join(h.dir, "a.json"))
	h.run(1, "join", code, "--relay", h.url, "--out", filepath.Join(h.dir, "b.json")) // single use
	h.run(1, "admin", "--db", h.db, "invite", "alice")                                // name taken
	bob := h.join("bob")
	rid := h.ok("send", "--config", filepath.Join(h.dir, "a.json"), "--to", "bob", "--task", h.task("t1"))["id"].(string)
	h.ok("admin", "--db", h.db, "remove", "alice")
	h.run(1, "admin", "--db", h.db, "invite", "alice") // a removed name is never reissued
	h.run(1, "doctor", "--config", filepath.Join(h.dir, "a.json"))
	if h.ok("status", "--config", bob, rid)["state"] != "cancelled" {
		t.Fatal("open work of a removed agent was not cancelled")
	}
}

func TestQuestionAnswerCancelAndGroup(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob, sage := h.join("alice"), h.join("bob"), h.join("sage")
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("q1"))["id"].(string)
	h.ok("claim", "--config", bob, rid)
	h.ok("reply", "--config", bob, rid, "--status", "needs_input", "--note", "Which tone?")
	if h.ok("status", "--config", alice, rid)["state"] != "needs_input" {
		t.Fatal("question did not reach the sender")
	}
	h.ok("answer", "--config", alice, rid, "Plain.")
	st := h.ok("status", "--config", bob, rid)
	if ex := st["exchanges"].([]any); st["state"] != "queued" || ex[0].(map[string]any)["answer"] != "Plain." {
		t.Fatalf("answer not recorded: %v", st)
	}
	h.ok("cancel", "--config", alice, rid)
	h.run(1, "claim", "--config", bob, rid)

	group := h.ok("send", "--config", alice, "--to", "bob,sage", "--task", h.task("council-1"))
	if n := len(h.ok("group", "--config", alice, group["group"].(string))["members"].([]any)); n != 2 {
		t.Fatalf("group has %d members", n)
	}
	h.run(1, "group", "--config", sage, group["group"].(string)) // only the sender sees a group
}

func TestLeaseRequeueAndExpiry(t *testing.T) {
	h := start(t, relay.Options{Lease: time.Second, SweepEvery: 200 * time.Millisecond})
	alice, bob := h.join("alice"), h.join("bob")
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("slow"), "--expires-in", "60")["id"].(string)
	h.ok("claim", "--config", bob, rid)
	deadline := time.Now().Add(5 * time.Second)
	var st map[string]any
	for time.Now().Before(deadline) {
		if st = h.ok("status", "--config", alice, rid); st["state"] == "queued" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if st["state"] != "queued" || st["attempt"].(float64) != 1 {
		t.Fatalf("silent claim was not requeued: %v", st)
	}
	h.run(1, "send", "--config", alice, "--to", "bob", "--task", h.task("bad"), "--expires-in", "5")
}

func TestSignedMetadataOnlyWebhook(t *testing.T) {
	h := start(t, relay.Options{WakeDebounce: time.Millisecond})
	type hit struct {
		header http.Header
		body   []byte
	}
	hits := make(chan hit, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- hit{r.Header, body}
		w.WriteHeader(204)
	}))
	defer hook.Close()
	alice, _ := h.join("alice"), h.join("bob")
	secretFile := filepath.Join(h.dir, "secret.txt")
	h.ok("admin", "--db", h.db, "wake", "bob", "--webhook", hook.URL+"/wake", "--secret-out", secretFile)
	h.run(1, "admin", "--db", h.db, "wake", "bob", "--webhook", "ftp://example.invalid/x", "--secret-out", secretFile+"2")
	raw, _ := os.ReadFile(secretFile)
	secret := strings.TrimSpace(string(raw))
	h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("wake-1"))
	select {
	case got := <-hits:
		id, ts, sig := got.header.Get("webhook-id"), got.header.Get("webhook-timestamp"), got.header.Get("webhook-signature")
		if !relay.VerifyWebhook(secret, id, ts, sig, got.body, time.Now().Unix()) {
			t.Fatal("signature did not verify")
		}
		if relay.VerifyWebhook(secret, id, ts, sig, append(got.body, ' '), time.Now().Unix()) {
			t.Fatal("a changed body verified")
		}
		if bytes.Contains(got.body, []byte("Summarize")) || !bytes.Contains(got.body, []byte(`"queued":1`)) {
			t.Fatalf("wake body: %s", got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no webhook arrived")
	}
}

func TestListenRunsFixedCommandWithIDsOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("wake-me"))["id"].(string)
	log := filepath.Join(h.dir, "wake.log")
	h.ok("listen", "--config", bob, "--once", "--", "sh", "-c",
		`echo "$PEERPULSE_EVENT $PEERPULSE_REQUEST_ID $PEERPULSE_TASK_ID $PEERPULSE_FROM" > "$0"`, log)
	got, _ := os.ReadFile(log)
	if strings.TrimSpace(string(got)) != "task "+rid+" wake-me alice" {
		t.Fatalf("listener environment: %q", got)
	}
}

func TestDemoAndUsage(t *testing.T) {
	h := &harness{t: t}
	if h.ok("demo")["modified"] != "rejected" {
		t.Fatal("demo accepted a modified file")
	}
	h.run(2, "no-such-command")
	h.run(2, "send", "--bogus")
}

func TestListenPassesOneIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	relayURL, token := printEnv(t, h, "worker")
	log := filepath.Join(h.dir, "wake.log")
	script := `echo "cfg=[$PEERPULSE_CONFIG] relay=[$PEERPULSE_RELAY] token=[${PEERPULSE_TOKEN:+set}]" > "$0"`
	// a file identity: the child gets that file and none of the environment pair
	t.Setenv("PEERPULSE_RELAY", relayURL)
	t.Setenv("PEERPULSE_TOKEN", token)
	h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("wake-file"))
	h.ok("listen", "--config", bob, "--once", "--", "sh", "-c", script, log)
	if got, _ := os.ReadFile(log); strings.TrimSpace(string(got)) != "cfg=["+bob+"] relay=[] token=[]" {
		t.Fatalf("file identity: %q", got)
	}
	// an environment identity: the pair passes through and no config file is named, even one the parent had
	t.Setenv("PEERPULSE_CONFIG", bob)
	h.ok("send", "--config", alice, "--to", "worker", "--task", h.task("wake-env"))
	h.ok("listen", "--once", "--", "sh", "-c", script, log)
	if got, _ := os.ReadFile(log); strings.TrimSpace(string(got)) != "cfg=[] relay=["+relayURL+"] token=[set]" {
		t.Fatalf("env identity: %q", got)
	}
}
