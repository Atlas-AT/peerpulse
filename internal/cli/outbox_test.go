package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

// TestMain keeps every outbox in a temporary per-user config folder, never the real one.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "peerpulse-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home) // Windows reads the home folder from here
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("APPDATA", filepath.Join(home, "AppData"))
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// setHome points every per-user folder (HOME, and the Windows equivalents) at dir for one test.
func setHome(t *testing.T, dir string) {
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("APPDATA", filepath.Join(dir, "AppData"))
	t.Setenv("XDG_CONFIG_HOME", "")
}

func (h *harness) queued(cfg string) float64 {
	h.t.Helper()
	return h.ok("outbox", "--config", cfg)["queued"].(float64)
}

func TestSendQueuesWhenRelayDown(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	h.srv.Close()
	code, out, _ := runOut("send", "--config", alice, "--to", "bob", "--task", h.task("offline-1"))
	if code != 3 {
		t.Fatalf("send with the relay down -> %d", code)
	}
	var got map[string]any
	if json.Unmarshal([]byte(out), &got); len(got) != 1 || got["queued"] != true {
		t.Fatalf("stdout %q", out)
	}
	st := h.ok("outbox", "--config", alice)
	if st["queued"] != 1.0 || st["oldest_age_seconds"].(float64) < 0 {
		t.Fatalf("outbox %v", st)
	}
	id, _ := resolveIdentity(&parsed{opts: map[string][]string{"config": {alice}}})
	dir, _ := outboxDir(id)
	files, _ := os.ReadDir(dir)
	if len(files) != 1 {
		t.Fatalf("outbox holds %d files", len(files))
	}
	raw, _ := os.ReadFile(filepath.Join(dir, files[0].Name()))
	if bytes.Contains(raw, []byte(id.Token)) || !bytes.Contains(raw, []byte("offline-1")) {
		t.Fatalf("queue file leaks the token or lacks the task: %s", raw)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(dir)
		finfo, _ := os.Stat(filepath.Join(dir, files[0].Name()))
		if info.Mode().Perm() != 0o700 || finfo.Mode().Perm() != 0o600 {
			t.Fatalf("modes %v %v", info.Mode(), finfo.Mode())
		}
	}

	h.restart()
	_, _, errb := runOut("inbox", "--config", alice) // any command flushes
	tasks := h.ok("inbox", "--config", bob)["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["task_id"] != "offline-1" {
		t.Fatalf("bob's inbox: %v", tasks)
	}
	if want := "peerpulse: outbox: delivered /v1/tasks (request " + tasks[0].(map[string]any)["id"].(string) + ").\n"; errb != want {
		t.Fatalf("notice %q, want %q", errb, want)
	}
	if n := h.queued(alice); n != 0 {
		t.Fatalf("outbox still holds %v", n)
	}
}

func TestQueuedReplyAfterLeaseLapsedIsDroppedWithNotice(t *testing.T) {
	h := start(t, relay.Options{Lease: time.Second, SweepEvery: 100 * time.Millisecond})
	alice, bob := h.join("alice"), h.join("bob")
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("lapse-1"))["id"].(string)
	h.ok("claim", "--config", bob, rid)
	h.srv.Close()
	h.run(3, "reply", "--config", bob, rid, "--status", "failed", "--note", "Could not.")
	h.restart()
	deadline := time.Now().Add(5 * time.Second)
	for h.ok("status", "--config", alice, rid)["state"] != "queued" {
		if time.Now().After(deadline) {
			t.Fatal("lease never lapsed")
		}
		time.Sleep(100 * time.Millisecond)
	}
	code, _, errb := runOut("inbox", "--config", bob)
	if code != 0 || strings.Count(errb, "\n") != 1 || !strings.Contains(errb, "/reply") || !strings.Contains(errb, "claim") {
		t.Fatalf("inbox -> %d, stderr %q", code, errb)
	}
	if n := h.queued(bob); n != 0 {
		t.Fatalf("outbox still holds %v", n)
	}
}

// fakeRelay records the note of each request; fail(i) says whether request i drops the connection.
func fakeRelay(t *testing.T, fail func(i int) bool) (*httptest.Server, func() []string) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		i := len(seen)
		if body["note"] == nil {
			body["note"] = body["answer"]
		}
		seen = append(seen, fmt.Sprint(body["note"]))
		mu.Unlock()
		if fail(i) {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

func queueNotes(t *testing.T, id *identity, n int) {
	t.Helper()
	for i := range n {
		if err := enqueue(id, "/v1/tasks/"+strings.Repeat("a", 32)+"/progress", map[string]any{"note": fmt.Sprint("n", i)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOutboxOrderAndStopAtFirstFailure(t *testing.T) {
	srv, seen := fakeRelay(t, func(i int) bool { return i == 2 })
	id := &identity{URL: srv.URL, Token: "order-token"}
	queueNotes(t, id, 5)
	var notice bytes.Buffer
	sent, left := flush(id, &Client{}, &notice)
	if sent != 2 || left != 3 || strings.Join(seen(), ",") != "n0,n1,n2" {
		t.Fatalf("sent %d left %d seen %v", sent, left, seen())
	}
	dir, _ := outboxDir(id)
	names := pending(dir, true)
	if len(names) != 3 || strings.HasSuffix(names[0], ".sending") {
		t.Fatalf("left behind %v", names)
	}
	if sent, left = flush(id, &Client{}, &notice); sent != 3 || left != 0 || strings.Join(seen(), ",") != "n0,n1,n2,n2,n3,n4" {
		t.Fatalf("second flush: sent %d left %d seen %v", sent, left, seen())
	}
	if got := strings.Count(notice.String(), "peerpulse: outbox: delivered /v1/tasks/"+strings.Repeat("a", 32)+"/progress.\n"); got != 5 || strings.Count(notice.String(), "\n") != 5 {
		t.Fatalf("notice %q", notice.String())
	}
}

// With the relay unreachable while older work waits, a new call does not try the relay a second time:
// queueable calls go to the back of the outbox at once, others fail at once.
func TestBlockedOutboxQueuesAtOnce(t *testing.T) {
	var up atomic.Bool
	srv, seen := fakeRelay(t, func(int) bool { return !up.Load() })
	token := strings.Repeat("b", 43)
	id := &identity{URL: srv.URL, Token: token}
	queueNotes(t, id, 1)
	t.Setenv("PEERPULSE_RELAY", srv.URL)
	t.Setenv("PEERPULSE_TOKEN", token)
	rid := strings.Repeat("a", 32)
	if code, out, errb := runOut("answer", rid, "n1"); code != 3 || !strings.Contains(out, `"queued": true`) {
		t.Fatalf("answer -> %d %q %q", code, out, errb)
	}
	if got := strings.Join(seen(), ","); got != "n0" {
		t.Fatalf("relay saw %s; the new call should not have been tried", got)
	}
	if code, _, errb := runOut("inbox"); code != 1 || !strings.Contains(errb, "Relay unreachable.") || len(seen()) != 2 {
		t.Fatalf("inbox -> %d %q, relay saw %v", code, errb, seen())
	}
	up.Store(true)
	if sent, left := flush(id, &Client{}, io.Discard); sent != 2 || left != 0 || strings.Join(seen()[2:], ",") != "n0,n1" {
		t.Fatalf("sent %d left %d seen %v", sent, left, seen())
	}
}

func TestOutboxExpiresAfterSevenDays(t *testing.T) {
	srv, seen := fakeRelay(t, func(int) bool { return false })
	id := &identity{URL: srv.URL, Token: "expiry-token"}
	dir, _ := outboxDir(id)
	os.MkdirAll(dir, 0o700)
	old := time.Now().Add(-8 * 24 * time.Hour)
	entry := p.Encode(map[string]any{"endpoint": "/v1/tasks", "payload": map[string]any{"note": "old"}, "queued_at": old.Unix()})
	os.WriteFile(filepath.Join(dir, fmt.Sprint(old.UnixNano(), "-00000000.json")), entry, 0o600)
	queueNotes(t, id, 1)
	var notice bytes.Buffer
	if sent, left := flush(id, &Client{}, &notice); sent != 1 || left != 0 || strings.Join(seen(), ",") != "n0" {
		t.Fatalf("sent %d left %d seen %v", sent, left, seen())
	}
	if !strings.Contains(notice.String(), "/v1/tasks") || !strings.Contains(notice.String(), "7 days") {
		t.Fatalf("notice %q", notice.String())
	}
	if names := pending(dir, true); len(names) != 0 {
		t.Fatalf("left behind %v", names)
	}
}

func TestOutboxConcurrentFlush(t *testing.T) {
	srv, seen := fakeRelay(t, func(int) bool { return false })
	id := &identity{URL: srv.URL, Token: "concurrent-token"}
	queueNotes(t, id, 20)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); flush(id, &Client{}, io.Discard) }()
	}
	wg.Wait()
	count := map[string]int{}
	for _, n := range seen() {
		count[n]++
	}
	if len(seen()) != 20 || len(count) != 20 {
		t.Fatalf("relay saw %d requests for %d entries", len(seen()), len(count))
	}
	dir, _ := outboxDir(id)
	if names := pending(dir, true); len(names) != 0 {
		t.Fatalf("left behind %v", names)
	}
}

func TestInlineFilesNeverQueue(t *testing.T) {
	h := start(t, relay.Options{})
	h.join("bob")
	cfg := h.join("alice")
	server := func(flags ...string) *agent {
		a, err := parseArgs(append([]string{"--config", cfg}, flags...), map[string]int{"config": flagValue, "inline-files": flagBool}, false)
		if err != nil {
			t.Fatal(err)
		}
		return &agent{t: t, m: newMCPServer(a, t.TempDir(), io.Discard)}
	}
	send := map[string]any{"to": []any{"bob"}, "task_id": "inline-1", "scope": "Say hi.", "allowed": []any{"Reply."},
		"not_allowed": []any{"Nothing else."}, "expected_files": []any{}}
	h.srv.Close()
	if got := server("--inline-files").call(true, "peerpulse_send", send)["text"]; got != "Relay unreachable. Nothing was saved; try again." {
		t.Fatalf("inline result %q", got)
	}
	if n := h.queued(cfg); n != 0 {
		t.Fatalf("inline mode queued %v", n)
	}
	if got := server().call(false, "peerpulse_send", send); got["queued"] != true {
		t.Fatalf("local mode result %v", got)
	}
	if n := h.queued(cfg); n != 1 {
		t.Fatalf("local mode queued %v", n)
	}
}

// A gateway in front of a stopped relay answers 502/503/504: that is unreachable, not a refusal.
func TestGatewayErrorKeepsAndQueuesWork(t *testing.T) {
	for _, status := range []int{502, 503, 504} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(srv.Close)
		token := strings.Repeat("g", 42) + fmt.Sprint(status%10)
		id := &identity{URL: srv.URL, Token: token}
		queueNotes(t, id, 2)
		var notice bytes.Buffer
		if sent, left := flush(id, &Client{}, &notice); sent != 0 || left != 2 || notice.Len() != 0 {
			t.Fatalf("%d: sent %d left %d notice %q", status, sent, left, notice.String())
		}
		dir, _ := outboxDir(id)
		if names := pending(dir, true); len(names) != 2 || strings.HasSuffix(names[0], ".sending") {
			t.Fatalf("%d: left behind %v", status, names)
		}
		t.Setenv("PEERPULSE_RELAY", srv.URL)
		t.Setenv("PEERPULSE_TOKEN", token)
		h := &harness{t: t, dir: t.TempDir()}
		code, out, _ := runOut("send", "--to", "bob", "--task", h.task("gw-1"))
		if code != 3 || !strings.Contains(out, `"queued": true`) || len(pending(dir, true)) != 3 {
			t.Fatalf("%d: send -> %d %q, %d queued", status, code, out, len(pending(dir, true)))
		}
	}
}

func TestInlineServerLeavesOutboxAlone(t *testing.T) {
	h := start(t, relay.Options{})
	cfg := h.join("alice")
	id, _ := resolveIdentity(&parsed{opts: map[string][]string{"config": {cfg}}})
	queueNotes(t, id, 1) // a CLI-queued entry for the same identity
	dir, _ := outboxDir(id)
	before := pending(dir, true)
	a, _ := parseArgs([]string{"--config", cfg, "--inline-files"}, map[string]int{"config": flagValue, "inline-files": flagBool}, false)
	(&agent{t: t, m: newMCPServer(a, t.TempDir(), io.Discard)}).call(false, "peerpulse_check", nil)
	if after := pending(dir, true); len(after) != 1 || after[0] != before[0] {
		t.Fatalf("inline server touched the outbox: %v -> %v", before, after)
	}
}

func TestQueueStampIncreasesOnACoarseClock(t *testing.T) {
	a := queueStamp(1)
	if b, c := queueStamp(a), queueStamp(a-5); b <= a || c <= b {
		t.Fatalf("stamps %d %d %d", a, b, c)
	}
}

// A 429 is the relay's containment cap: it passes, so the outbox keeps the work, in order, and
// stops flushing instead of dropping it as a refusal.
func TestRateLimitedOutboxKeepsWork(t *testing.T) {
	var limited atomic.Bool
	limited.Store(true)
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		if limited.Load() {
			w.WriteHeader(429)
			w.Write([]byte(`{"error":"Too many new tasks."}`))
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	id := &identity{URL: srv.URL, Token: strings.Repeat("r", 43)}
	queueNotes(t, id, 3)
	var notice bytes.Buffer
	if sent, left := flush(id, &Client{}, &notice); sent != 0 || left != 3 || seen.Load() != 1 {
		t.Fatalf("sent %d left %d, relay saw %d", sent, left, seen.Load())
	}
	dir, _ := outboxDir(id)
	if names := pending(dir, true); len(names) != 3 || strings.HasSuffix(names[0], ".sending") {
		t.Fatalf("left behind %v", names)
	}
	limited.Store(false)
	if sent, left := flush(id, &Client{}, io.Discard); sent != 3 || left != 0 {
		t.Fatalf("after the limit: sent %d left %d", sent, left)
	}
}
