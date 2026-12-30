//go:build !windows

package worker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

const testInterval = 200 * time.Millisecond

// recordingRelay remembers every call so tests can check what the worker sent.
type recordingRelay struct {
	Relay
	mu      sync.Mutex
	calls   []recordedCall
	inject  func(endpoint string, payload any) error   // when set and non-nil for a call, returned instead of calling the relay
	rewrite func(endpoint string, resp map[string]any) // when set, may change a successful response
}

type recordedCall struct {
	endpoint string
	payload  any
}

func (r *recordingRelay) Object(endpoint string, payload any, timeout time.Duration) (map[string]any, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{endpoint, payload})
	r.mu.Unlock()
	if r.inject != nil {
		if err := r.inject(endpoint, payload); err != nil {
			return nil, err
		}
	}
	m, err := r.Relay.Object(endpoint, payload, timeout)
	if err == nil && r.rewrite != nil {
		r.rewrite(endpoint, m)
	}
	return m, err
}

type harness struct {
	t                 *testing.T
	srv               *relay.Server
	base, runs        string
	wtok, alice, mall string // worker, authorized sender and unauthorized sender tokens
	cfg               WorkerConfig
	fake              *fakeAdapter
	rec               *recordingRelay
	sup               *Supervisor
}

func newToken(t *testing.T) string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// newHarness starts a real relay with worker laptop-claude (kind=worker, From alice) and senders
// alice and mallory, and a Supervisor over a fake adapter running script. Run is not started.
func newHarness(t *testing.T, script string) *harness {
	t.Helper()
	return newHarnessOpts(t, script, relay.Options{})
}

// newHarnessOpts is newHarness with relay options (a short lease, say).
func newHarnessOpts(t *testing.T, script string, opts relay.Options) *harness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	runs, err := RunsRoot()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := relay.Listen(filepath.Join(t.TempDir(), "relay.sqlite3"), 0, opts)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(srv.Close)
	h := &harness{t: t, srv: srv, base: "http://127.0.0.1:" + strconv.Itoa(srv.Port()), runs: runs}
	code, _, err := relay.MachineInvite(srv.DB(), "laptop", []string{"claude"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	joined := h.call("", "/v1/join", map[string]any{"code": code})
	h.wtok = joined["agents"].([]any)[0].(map[string]any)["token"].(string)
	h.alice, h.mall = newToken(t), newToken(t)
	for name, tok := range map[string]string{"alice": h.alice, "mallory": h.mall} {
		if err := relay.AddAgent(srv.DB(), name, p.TokenDigest(tok)); err != nil {
			t.Fatal(err)
		}
	}
	h.cfg = WorkerConfig{Agent: "laptop-claude", URL: h.base, Token: h.wtok, Vendor: "claude", Model: "claude-test-model", From: []string{"alice"}}
	h.fake = &fakeAdapter{script: writeScript(t, script)}
	h.sup = &Supervisor{Dir: t.TempDir(), RunsRoot: runs, Adapters: map[string]Adapter{"claude": h.fake},
		Now: time.Now, Interval: testInterval}
	h.rec = &recordingRelay{}
	h.sup.Relay = func(w WorkerConfig) Relay {
		h.rec.Relay = HTTPRelay{URL: w.URL, Token: w.Token}
		return h.rec
	}
	return h
}

// start saves the worker config and runs the supervisor until the test ends. It returns the
// supervisor's cancel and a channel closed when Run has returned.
func (h *harness) start() (context.CancelFunc, <-chan struct{}) {
	h.t.Helper()
	if err := SaveWorker(h.sup.Dir, h.cfg); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.sup.Run(ctx); close(done) }()
	h.t.Cleanup(func() { cancel(); <-done })
	return cancel, done
}

func (h *harness) call(token, endpoint string, payload any) map[string]any {
	h.t.Helper()
	m, err := HTTPRelay{URL: h.base, Token: token}.Object(endpoint, payload, 10*time.Second)
	if err != nil {
		h.t.Fatalf("%s: %v", endpoint, err)
	}
	return m
}

// send posts a task expecting out.txt with input in.txt and returns its request id.
func (h *harness) send(token, taskID string) string {
	h.t.Helper()
	task := map[string]any{"task_id": taskID, "scope": "Write out.txt.", "allowed": []any{"Write out.txt."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"out.txt"}}
	files := []any{p.NewFile("in.txt", []byte("hello\n")).Wire()}
	return h.call(token, "/v1/tasks", map[string]any{"to": "laptop-claude", "task": task, "files": files})["id"].(string)
}

// task reads the task as its sender.
func (h *harness) task(rid string) map[string]any {
	h.t.Helper()
	return h.call(h.alice, "/v1/tasks/"+rid, nil)
}

// waitState waits until the task reaches state and returns it; the sender is alice or mallory.
func (h *harness) waitState(token, rid, state string, within time.Duration) map[string]any {
	h.t.Helper()
	var m map[string]any
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if m = h.call(token, "/v1/tasks/"+rid, nil); m["state"] == state {
			return m
		}
	}
	h.t.Fatalf("task %s state %v, want %s (%v)", rid, m["state"], state, m)
	return nil
}

func note(m map[string]any) any { return m["result"].(map[string]any)["note"] }

// events returns the relay's event names for rid, read as the sender.
func (h *harness) events(token, rid string) []string {
	h.t.Helper()
	var out []string
	for _, e := range h.call(token, "/v1/history?request="+rid, nil)["events"].([]any) {
		out = append(out, e.(map[string]any)["event"].(string))
	}
	return out
}

// waitRunsEmpty waits until no run folder is left.
func (h *harness) waitRunsEmpty(within time.Duration) {
	h.t.Helper()
	var ents []os.DirEntry
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ents, _ = os.ReadDir(h.runs); len(ents) == 0 {
			return
		}
	}
	h.t.Fatalf("run folders left: %v", ents)
}

func (h *harness) inflight() string { return inflightPath(h.sup.Dir, h.cfg.Agent) }

func gone(pgid int) bool { return syscall.Kill(-pgid, 0) != nil }

func TestUnauthorizedDeclinedWithoutRunning(t *testing.T) {
	for _, c := range []struct {
		name string
		from []string
	}{{"other-sender", []string{"alice"}}, {"empty-from", nil}} {
		t.Run(c.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			h := newHarness(t, "touch "+marker+"\necho x > out.txt")
			h.cfg.From = c.from
			h.start()
			sender := h.mall
			if c.from == nil {
				sender = h.alice // deny by default: even alice is declined
			}
			rid := h.send(sender, "t1")
			m := h.waitState(sender, rid, "declined", 10*time.Second)
			if note(m) != noteUnauthorized {
				t.Fatalf("note = %v", note(m))
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the script ran: %v", err)
			}
			if ents, _ := os.ReadDir(h.runs); len(ents) != 0 {
				t.Fatalf("a run folder was written: %v", ents)
			}
		})
	}
}

func TestHappyPathRepliesWithAttempt(t *testing.T) {
	h := newHarness(t, "cat .peerpulse/in/in.txt > out.txt\necho done >> out.txt\ngrep -q expected_files .peerpulse/task.json || exit 3")
	h.start()
	rid := h.send(h.alice, "t1")
	h.waitState(h.alice, rid, "answered", 15*time.Second)
	res := h.call(h.alice, "/v1/tasks/"+rid+"/result", nil)
	files, err := p.CheckFiles(res["files"])
	if err != nil || len(files) != 1 || files[0].Path != "out.txt" || string(files[0].Data) != "hello\ndone\n" {
		t.Fatalf("result files = %v %v", files, err)
	}
	if note(h.task(rid)) != noteDone {
		t.Fatalf("note = %v", note(h.task(rid)))
	}
	ev := h.events(h.alice, rid)
	if ev[len(ev)-1] != "reply" {
		t.Fatalf("events = %v", ev)
	}
	h.rec.mu.Lock()
	var replies []any
	for _, c := range h.rec.calls {
		if c.endpoint == "/v1/tasks/"+rid+"/reply" {
			replies = append(replies, c.payload)
		}
	}
	h.rec.mu.Unlock()
	if len(replies) != 1 || replies[0].(map[string]any)["attempt"] != int64(0) {
		t.Fatalf("reply payloads = %v", replies)
	}
	h.waitRunsEmpty(5 * time.Second)
	if _, err := os.Stat(h.inflight()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-flight file left: %v", err)
	}
}

// waitPGID waits for the in-flight file to carry the run's process group.
func (h *harness) waitPGID() InFlight {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if f, err := readInFlight(h.inflight()); err == nil && f.PGID > 0 {
			return f
		}
	}
	h.t.Fatal("no in-flight file with a PGID")
	return InFlight{}
}

func TestCancelStopsRun(t *testing.T) {
	h := newHarness(t, "sleep 30")
	h.start()
	rid := h.send(h.alice, "t1")
	f := h.waitPGID()
	if f.RID != rid || gone(f.PGID) {
		t.Fatalf("in-flight = %+v", f)
	}
	h.call(h.alice, "/v1/tasks/"+rid+"/cancel", map[string]any{})
	cancelled := time.Now()
	for !gone(f.PGID) {
		if time.Since(cancelled) > 2*testInterval {
			t.Fatal("the process group outlived 2*Interval after cancel")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.waitRunsEmpty(10 * time.Second)
	if _, err := os.Stat(h.inflight()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-flight file left: %v", err)
	}
	for _, e := range h.events(h.alice, rid) {
		if e == "reply" {
			t.Fatal("a reply was posted after cancel")
		}
	}
}

// Any other 409 on progress (here a stale attempt) means the task was handed out again, and a
// 401, 403 or 404 means the worker lost the task: stop, discard and post nothing.
func TestStaleProgressDiscardsRun(t *testing.T) {
	for _, status := range []int{409, 401, 403, 404} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			h := newHarness(t, "sleep 30")
			h.rec.inject = func(endpoint string, _ any) error {
				if strings.HasSuffix(endpoint, "/progress") {
					return &RelayError{Status: status, Msg: "refused"}
				}
				return nil
			}
			h.start()
			rid := h.send(h.alice, "t1")
			f := h.waitPGID()
			h.waitRunsEmpty(10 * time.Second)
			if !gone(f.PGID) {
				t.Fatal("the run's group outlived the progress refusal")
			}
			for _, e := range h.events(h.alice, rid) {
				if e == "reply" {
					t.Fatal("a reply was posted for a lost task")
				}
			}
		})
	}
}

// Progress network errors are retried on the next tick; they never kill the run.
func TestProgressNetworkErrorKeepsRunning(t *testing.T) {
	h := newHarness(t, "sleep 1\necho x > out.txt")
	var mu sync.Mutex
	failed := 0
	h.rec.inject = func(endpoint string, _ any) error {
		if strings.HasSuffix(endpoint, "/progress") {
			mu.Lock()
			defer mu.Unlock()
			failed++
			return errors.New("connection refused")
		}
		return nil
	}
	h.start()
	rid := h.send(h.alice, "t1")
	h.waitState(h.alice, rid, "answered", 15*time.Second)
	mu.Lock()
	defer mu.Unlock()
	if failed < 2 {
		t.Fatalf("only %d progress calls were tried", failed)
	}
}

func TestTimeoutFails(t *testing.T) {
	h := newHarness(t, "sleep 30")
	h.cfg.Timeout = 300 * time.Millisecond
	h.start()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteTimeout {
		t.Fatalf("note = %v", note(m))
	}
	h.waitRunsEmpty(5 * time.Second)
}

func TestWatchErrorKills(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The sleeper starts before UNSAFE, so the kill never races sh forking it (that only costs the grace).
	h := newHarness(t, "echo $$ > "+pidFile+"\nsleep 30 &\nsleep 0.2\necho UNSAFE\nwait")
	h.start()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteUnsafeRun {
		t.Fatalf("note = %v", note(m))
	}
	b, _ := os.ReadFile(pidFile)
	pgid, err := strconv.Atoi(string(b[:len(b)-1]))
	if err != nil || !gone(pgid) {
		t.Fatalf("the run's group %q is still alive (%v)", b, err)
	}
	// A failed security check stops claiming until restart.
	next := h.send(h.alice, "t2")
	time.Sleep(5 * testInterval)
	if st := h.task(next)["state"]; st != "queued" {
		t.Fatalf("the worker kept claiming after a Watch error: %v", st)
	}
}

func TestPreRunFailureRunsNothing(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "touch "+marker)
	h.fake.preRun = func(context.Context) error { return errors.New("unsafe config") }
	h.start()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteUnsafe {
		t.Fatalf("note = %v", note(m))
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the script ran: %v", err)
	}
	next := h.send(h.alice, "t2")
	time.Sleep(5 * testInterval)
	if st := h.task(next)["state"]; st != "queued" {
		t.Fatalf("the worker kept claiming after PreRun failed: %v", st)
	}
}

func TestOutputsMismatchFails(t *testing.T) {
	h := newHarness(t, "echo x > out.txt\necho y > extra.txt")
	h.start()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteOutputs {
		t.Fatalf("note = %v", note(m))
	}
	h.waitRunsEmpty(5 * time.Second)
}

func TestNonZeroExitFails(t *testing.T) {
	h := newHarness(t, "echo x > out.txt\necho secret-stderr >&2\nexit 7")
	h.start()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != noteVendor {
		t.Fatalf("note = %v", note(m))
	}
}

func TestRateLimitDeclinesSeventh(t *testing.T) {
	h := newHarness(t, "echo x > out.txt")
	var mu sync.Mutex
	clock := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	h.sup.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	h.start()
	var rids []string
	for i := range 7 {
		rids = append(rids, h.send(h.alice, fmt.Sprintf("t%d", i)))
	}
	for _, rid := range rids[:6] {
		h.waitState(h.alice, rid, "answered", 30*time.Second)
	}
	if m := h.waitState(h.alice, rids[6], "declined", 10*time.Second); note(m) != noteRate {
		t.Fatalf("note = %v", note(m))
	}
	// The window slides: an hour later alice is accepted again.
	mu.Lock()
	clock = clock.Add(time.Hour + time.Second)
	mu.Unlock()
	h.waitState(h.alice, h.send(h.alice, "t7"), "answered", 15*time.Second)
}

func TestUnauthorizedFloodDoesNotStarve(t *testing.T) {
	// More than one inbox page (100) from one sender, past the relay's default per-minute cap.
	h := newHarnessOpts(t, "echo x > out.txt", relay.Options{MaxRate: 200})
	var flood []string
	for i := range 150 {
		flood = append(flood, h.send(h.mall, fmt.Sprintf("spam-%d", i)))
	}
	rid := h.send(h.alice, "real")
	h.start()
	h.waitState(h.alice, rid, "answered", 60*time.Second)
	for _, f := range []string{flood[0], flood[99], flood[149]} {
		if st := h.call(h.mall, "/v1/tasks/"+f, nil)["state"]; st != "declined" {
			t.Fatalf("flood task %s = %v", f, st)
		}
	}
}

// claimTask sends a task from alice and claims it as the worker; it returns the rid and attempt.
func (h *harness) claimTask() (string, int64) {
	h.t.Helper()
	rid := h.send(h.alice, "t1")
	n, _ := p.IsInt(h.call(h.wtok, "/v1/tasks/"+rid+"/claim", map[string]any{})["attempt"])
	return rid, n
}

// sleeper starts /bin/sleep as its own group in dir with an empty environment.
// The returned channel closes once it has exited and been reaped.
func sleeper(t *testing.T, dir string) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "60")
	cmd.Dir, cmd.Env = dir, []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-done })
	return cmd.Process.Pid, done
}

func newRunID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func TestRecoverReleasesAndKills(t *testing.T) {
	// pgid 0: the supervisor died between Start and recording the group; KillRun still finds it.
	for _, recorded := range []string{"pgid", "zero"} {
		t.Run(recorded, func(t *testing.T) {
			h := newHarness(t, "")
			if err := SaveWorker(h.sup.Dir, h.cfg); err != nil {
				t.Fatal(err)
			}
			rid, attempt := h.claimTask()
			id := newRunID()
			l, err := NewLayout(h.runs, id)
			if err != nil {
				t.Fatal(err)
			}
			pid, exited := sleeper(t, l.Work)
			f := InFlight{RID: rid, Attempt: attempt, PGID: pid, Run: id}
			if recorded == "zero" {
				f.PGID = 0
			}
			if err := writeInFlight(h.inflight(), f); err != nil {
				t.Fatal(err)
			}
			// A leftover run folder with no in-flight file goes too.
			if _, err := NewLayout(h.runs, newRunID()); err != nil {
				t.Fatal(err)
			}
			if err := h.sup.Recover(context.Background()); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Fatal("the run's group survived Recover")
			}
			check := func() {
				m := h.task(rid)
				if n, _ := p.IsInt(m["attempt"]); m["state"] != "queued" || n != attempt+1 {
					t.Fatalf("task = %v, want queued with attempt %d", m, attempt+1)
				}
				if _, err := os.Stat(h.inflight()); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("in-flight file left: %v", err)
				}
				if ents, _ := os.ReadDir(h.runs); len(ents) != 0 {
					t.Fatalf("run folders left: %v", ents)
				}
			}
			check()
			if err := h.sup.Recover(context.Background()); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

// A recorded pgid may belong to an unrelated group after a restart: Recover must not signal it.
func TestRecoverSparesUnrelatedGroup(t *testing.T) {
	h := newHarness(t, "")
	if err := SaveWorker(h.sup.Dir, h.cfg); err != nil {
		t.Fatal(err)
	}
	rid, attempt := h.claimTask()
	id := newRunID()
	if _, err := NewLayout(h.runs, id); err != nil {
		t.Fatal(err)
	}
	pid, exited := sleeper(t, t.TempDir()) // no PP_RUN, cwd outside the run, no marker
	if err := writeInFlight(h.inflight(), InFlight{RID: rid, Attempt: attempt, PGID: pid, Run: id}); err != nil {
		t.Fatal(err)
	}
	if err := h.sup.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Fatal("Recover killed an unrelated process group")
	case <-time.After(300 * time.Millisecond):
	}
	if gone(pid) {
		t.Fatal("the unrelated group is gone")
	}
	if m := h.task(rid); m["state"] != "queued" {
		t.Fatalf("task = %v, want queued", m)
	}
}

func TestWorkerFileModeChecked(t *testing.T) {
	dir := t.TempDir()
	w := WorkerConfig{Agent: "laptop-claude", URL: "http://127.0.0.1:1", Token: "t", Vendor: "claude", Model: "claude-test-model", From: []string{"alice"}}
	if err := SaveWorker(dir, w); err != nil {
		t.Fatal(err)
	}
	ws, err := LoadWorkers(dir)
	if err != nil || len(ws) != 1 || ws[0].Agent != "laptop-claude" || ws[0].From[0] != "alice" {
		t.Fatalf("load = %+v %v", ws, err)
	}
	file := filepath.Join(dir, "workers", "laptop-claude.json")
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved mode = %v %v", fi.Mode(), err)
	}
	os.Chmod(file, 0o644)
	if _, err := LoadWorkers(dir); err == nil {
		t.Fatal("a 0644 worker file was accepted")
	}
	os.Chmod(file, 0o600)
	os.Chmod(filepath.Join(dir, "workers"), 0o755)
	if _, err := LoadWorkers(dir); err == nil {
		t.Fatal("a worker file in a 0755 folder was accepted")
	}
	os.Chmod(filepath.Join(dir, "workers"), 0o700)
	// The real file elsewhere, and workers/laptop-claude.json a symlink to it.
	elsewhere := filepath.Join(dir, "elsewhere.json")
	if err := os.Rename(file, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, file); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWorkers(dir); err == nil {
		t.Fatal("a symlinked worker file was accepted")
	}
}

// I1: a child left in the run's own group at a clean exit, invisible to KillRun's detectors (no
// env, cwd outside the run, marker closed), is killed with the group. That is ordinary CLI
// behaviour, so the run then goes on as usual.
func TestGroupMemberLeftAtExitIsKilled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	h := newHarness(t, "(exec 3>&-; cd /; exec /usr/bin/env -i /bin/sleep 30 >/dev/null 2>&1 </dev/null) &\n"+
		"echo $! > "+pidFile+"\nsleep 0.5\necho x > out.txt\nexit 0")
	readPID := func() int {
		b, _ := os.ReadFile(pidFile)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		return pid
	}
	t.Cleanup(func() { // never leave the sleeper behind, even when the test fails
		if pid := readPID(); pid > 1 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	h.start()
	rid := h.send(h.alice, "t1")
	m := h.waitState(h.alice, rid, "answered", 20*time.Second)
	if note(m) != noteDone {
		t.Fatalf("note = %v", note(m))
	}
	pid := readPID()
	if pid <= 1 {
		t.Fatal("no pid recorded")
	}
	for deadline := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the group member left at exit is still alive")
		}
	}
	h.waitRunsEmpty(5 * time.Second)
	h.waitState(h.alice, h.send(h.alice, "t2"), "answered", 20*time.Second) // still claiming
}

// I2: on shutdown the task is released with its attempt, only once the run's group is gone.
func TestShutdownReleasesAfterGroupGone(t *testing.T) {
	h := newHarness(t, "sleep 30")
	var mu sync.Mutex
	pgid, releases := 0, []string{}
	h.rec.inject = func(endpoint string, payload any) error {
		if strings.HasSuffix(endpoint, "/release") {
			mu.Lock()
			defer mu.Unlock()
			releases = append(releases, fmt.Sprintf("gone=%v attempt=%v", pgid > 0 && gone(pgid), payload.(map[string]any)["attempt"]))
		}
		return nil
	}
	cancel, done := h.start()
	rid := h.send(h.alice, "t1")
	f := h.waitPGID()
	mu.Lock()
	pgid = f.PGID
	mu.Unlock()
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	mu.Lock()
	if len(releases) != 1 || releases[0] != "gone=true attempt=0" {
		t.Fatalf("releases = %v", releases)
	}
	mu.Unlock()
	m := h.task(rid)
	if n, _ := p.IsInt(m["attempt"]); m["state"] != "queued" || n != 1 {
		t.Fatalf("task = %v, want queued with attempt 1", m)
	}
	if ents, _ := os.ReadDir(h.runs); len(ents) != 0 {
		t.Fatalf("run folders left: %v", ents)
	}
	if _, err := os.Stat(h.inflight()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-flight file left: %v", err)
	}
}

// I2: a failed input fetch releases the task with its attempt before anything is written or run.
func TestInputFetchFailureReleases(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "touch "+marker+"\necho x > out.txt")
	var mu sync.Mutex
	failedOnce, releases := false, []string{}
	h.rec.inject = func(endpoint string, payload any) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(endpoint, "/inputs") && !failedOnce:
			failedOnce = true
			return errors.New("connection reset")
		case strings.HasSuffix(endpoint, "/release"):
			ents, _ := os.ReadDir(h.runs)
			_, err := os.Stat(marker)
			releases = append(releases, fmt.Sprintf("runs=%d ran=%v attempt=%v", len(ents), err == nil, payload.(map[string]any)["attempt"]))
		}
		return nil
	}
	h.start()
	rid := h.send(h.alice, "t1")
	m := h.waitState(h.alice, rid, "answered", 20*time.Second)
	if n, _ := p.IsInt(m["attempt"]); n != 1 {
		t.Fatalf("task = %v, want answered on attempt 1", m)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(releases) != 1 || releases[0] != "runs=0 ran=false attempt=0" {
		t.Fatalf("releases = %v", releases)
	}
}

// A Watch failure always halts the worker, even when the run also timed out.
func TestLateWatchErrorHalts(t *testing.T) {
	h := newHarness(t, "echo UNSAFE-LATE\nsleep 30")
	h.cfg.Timeout = 300 * time.Millisecond
	h.start()
	rid := h.send(h.alice, "t1")
	h.waitState(h.alice, rid, "failed", 15*time.Second)
	next := h.send(h.alice, "t2")
	time.Sleep(5 * testInterval)
	if st := h.task(next)["state"]; st != "queued" {
		t.Fatalf("the worker kept claiming after a Watch error: %v", st)
	}
}

// A claim answer without an integer attempt fails closed: nothing runs and nothing is posted.
func TestClaimWithoutAttemptRunsNothing(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "touch "+marker+"\necho x > out.txt")
	h.rec.rewrite = func(endpoint string, m map[string]any) {
		if strings.HasSuffix(endpoint, "/claim") {
			delete(m, "attempt")
		}
	}
	h.start()
	h.send(h.alice, "t1")
	h.send(h.mall, "t2")
	time.Sleep(5 * testInterval)
	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	for _, c := range h.rec.calls {
		if strings.HasSuffix(c.endpoint, "/reply") || strings.HasSuffix(c.endpoint, "/progress") || strings.HasSuffix(c.endpoint, "/inputs") {
			t.Fatalf("called %s after a claim without an attempt", c.endpoint)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the script ran: %v", err)
	}
	if ents, _ := os.ReadDir(h.runs); len(ents) != 0 {
		t.Fatalf("run folders written: %v", ents)
	}
}

// Recover: a release answered 404 (no such task for this worker) counts as done; 401 keeps the file.
func TestRecoverReleaseStatuses(t *testing.T) {
	for _, c := range []struct {
		name    string
		token   func(h *harness) string
		wantErr bool
	}{
		{"404", func(h *harness) string { return h.wtok }, false},
		{"401", func(h *harness) string { return newToken(t) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.cfg.Token = c.token(h)
			if err := SaveWorker(h.sup.Dir, h.cfg); err != nil {
				t.Fatal(err)
			}
			id := newRunID()
			if _, err := NewLayout(h.runs, id); err != nil {
				t.Fatal(err)
			}
			if err := writeInFlight(h.inflight(), InFlight{RID: newRunID(), Attempt: 0, Run: id}); err != nil {
				t.Fatal(err)
			}
			err := h.sup.Recover(context.Background())
			_, statErr := os.Stat(h.inflight())
			if c.wantErr {
				if err == nil || statErr != nil {
					t.Fatalf("Recover = %v, in-flight file: %v; want an error and the file kept", err, statErr)
				}
				return
			}
			if err != nil || !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("Recover = %v, in-flight file: %v; want done", err, statErr)
			}
		})
	}
}

// The run folders must live under RunsRoot(): Start's marker and KillRun's detectors look there.
func TestRunsRootMismatchRefused(t *testing.T) {
	h := newHarness(t, "")
	h.sup.RunsRoot = t.TempDir()
	if err := SaveWorker(h.sup.Dir, h.cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.sup.Run(ctx); err == nil { // nil after the timeout: it ran
		t.Fatal("Run accepted a RunsRoot other than RunsRoot()")
	}
	if err := h.sup.Recover(context.Background()); err == nil {
		t.Fatal("Recover accepted a RunsRoot other than RunsRoot()")
	}
}

// A shutdown during PreRun, or just before Start, releases the task and runs nothing.
func TestShutdownBeforeStartReleases(t *testing.T) {
	for _, c := range []struct {
		name   string
		result func(ctx context.Context) error
	}{
		{"prerun-error", func(ctx context.Context) error { return ctx.Err() }},
		{"before-start", func(context.Context) error { return nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			h := newHarness(t, "touch "+marker+"\necho x > out.txt")
			var mu sync.Mutex
			var cancel context.CancelFunc
			h.fake.preRun = func(ctx context.Context) error {
				mu.Lock()
				cancel()
				mu.Unlock()
				return c.result(ctx)
			}
			mu.Lock()
			cancel, _ = h.start()
			mu.Unlock()
			rid := h.send(h.alice, "t1")
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				m := h.task(rid)
				if n, _ := p.IsInt(m["attempt"]); m["state"] == "queued" && n == 1 {
					break // released with attempt 0
				}
				if (m["state"] != "queued" && m["state"] != "claimed") || time.Now().After(deadline) {
					t.Fatalf("task = %v, want released", m)
				}
			}
			h.waitRunsEmpty(5 * time.Second)
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the script ran: %v", err)
			}
			if n := h.fake.argvCalls.Load(); n != 0 {
				t.Fatalf("the vendor was started %d times after shutdown began", n)
			}
		})
	}
}

// Failures before anything runs: Ready and Detect are security checks (halt); a Start error is not.
func TestFailuresBeforeRun(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(h *harness)
		note  string
		halts bool
	}{
		// ready at Run's start, not at the claim (the binary changed meanwhile)
		{"ready", func(h *harness) {
			var calls atomic.Int32
			h.sup.Ready = func(WorkerConfig) (Binary, error) {
				if calls.Add(1) == 1 {
					return Binary{}, nil
				}
				return Binary{}, errors.New("not ready")
			}
		}, noteUnsafe, true},
		{"detect", func(h *harness) { h.fake.detectErr = errors.New("no binary") }, noteUnsafe, true},
		{"start", func(h *harness) { h.fake.path = filepath.Join(t.TempDir(), "missing") }, noteVendor, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			h := newHarness(t, "touch "+marker)
			c.setup(h)
			h.start()
			rid := h.send(h.alice, "t1")
			if m := h.waitState(h.alice, rid, "failed", 15*time.Second); note(m) != c.note {
				t.Fatalf("note = %v", note(m))
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the script ran: %v", err)
			}
			next := h.send(h.alice, "t2")
			if c.halts {
				time.Sleep(5 * testInterval)
				if st := h.task(next)["state"]; st != "queued" {
					t.Fatalf("the worker kept claiming: %v", st)
				}
				return
			}
			h.waitState(h.alice, next, "failed", 15*time.Second)
			h.waitRunsEmpty(5 * time.Second)
		})
	}
}

// Dir/state holds the in-flight files: it is narrowed to 0700 and may not be a symlink.
func TestStateDirIsPrivate(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	os.Mkdir(state, 0o755)
	f := InFlight{RID: newRunID(), Run: newRunID()}
	if err := writeInFlight(inflightPath(dir, "laptop-claude"), f); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(state); fi.Mode().Perm() != 0o700 {
		t.Fatalf("state mode = %v, want 0700", fi.Mode().Perm())
	}
	dir2 := t.TempDir()
	if err := os.Symlink(state, filepath.Join(dir2, "state")); err != nil {
		t.Fatal(err)
	}
	if err := writeInFlight(inflightPath(dir2, "laptop-claude"), f); err == nil {
		t.Fatal("wrote an in-flight file through a symlinked state folder")
	}
	if _, err := readInFlight(inflightPath(dir2, "laptop-claude")); err == nil {
		t.Fatal("read an in-flight file through a symlinked state folder")
	}
}

// P-2: the real Claude adapter's Watch fails at a bad init, and the run's group is killed then, not
// when the vendor exits.
func TestBadClaudeInitKillsPromptly(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	bad := filepath.Join(t.TempDir(), "init.jsonl")
	os.WriteFile(bad, []byte(strings.Replace(initLine, `"mcp_servers":[]`, `"mcp_servers":[{"name":"x"}]`, 1)+"\n"), 0o644)
	h := newHarness(t, "")
	fakeClaude(t, "echo $$ > '"+pidFile+"'\nsleep 60 &\nsleep 0.2\ncat '"+bad+"'\nwait")
	h.sup.Adapters["claude"] = &Claude{ManagedRoot: t.TempDir()}
	h.start()
	start := time.Now()
	rid := h.send(h.alice, "t1")
	if m := h.waitState(h.alice, rid, "failed", 20*time.Second); note(m) != noteUnsafeRun {
		t.Fatalf("note = %v", note(m))
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the bad init was acted on after %v", took)
	}
	b, _ := os.ReadFile(pidFile)
	pgid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || !gone(pgid) {
		t.Fatalf("the run's group %q is still alive (%v)", b, err)
	}
}

// I-1: a failed check kills the group at once, with no SIGTERM grace, so a vendor that ignores
// SIGTERM cannot go on working, and nothing it writes after the bad init is collected.
func TestBadInitKillsTermTrapperAtOnce(t *testing.T) {
	dir := t.TempDir()
	pidFile, late, bad := filepath.Join(dir, "pid"), filepath.Join(dir, "late"), filepath.Join(dir, "init.jsonl")
	initLine, _, _ := strings.Cut(readFixture(t, "stream.jsonl"), "\n")
	os.WriteFile(bad, []byte(strings.Replace(initLine, `"mcp_servers":[]`, `"mcp_servers":[{"name":"x"}]`, 1)+"\n"), 0o644)
	h := newHarness(t, "")
	// SIG_IGN is inherited, so sleep ignores SIGTERM too; "late" appears well inside the old 5 s grace.
	fakeClaude(t, "trap '' TERM\necho $$ > '"+pidFile+"'\ncat '"+bad+"'\necho x > out.txt\n"+
		"sleep 2\ntouch '"+late+"'\nwhile :; do echo x > out.txt; echo '{}'; sleep 0.1; done")
	h.sup.Adapters["claude"] = &Claude{ManagedRoot: t.TempDir()}
	h.start()
	rid := h.send(h.alice, "t1")
	m := h.waitState(h.alice, rid, "failed", 20*time.Second)
	if note(m) != noteUnsafeRun {
		t.Fatalf("note = %v", note(m))
	}
	if files, _ := m["result"].(map[string]any)["files"].([]any); len(files) != 0 {
		t.Fatalf("files collected after a bad init: %v", files)
	}
	b, _ := os.ReadFile(pidFile)
	pgid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || !gone(pgid) {
		t.Fatalf("the run's group %q is still alive (%v)", b, err)
	}
	if _, err := os.Stat(late); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the vendor kept running after the bad init")
	}
}

// pipelineStep has token send a two-step pipeline, first (writes a.txt) then laptop-claude (out.txt),
// and promotes step 1 by hand, as the relay does once step 0 is answered. It returns step 1's id.
func (h *harness) pipelineStep(token, first string) string {
	h.t.Helper()
	contract := func(id, out string) map[string]any {
		return map[string]any{"task_id": id, "scope": "Write " + out + ".", "allowed": []any{"Write " + out + "."},
			"not_allowed": []any{"Anything else."}, "expected_files": []any{out}}
	}
	then := []any{map[string]any{"to": "laptop-claude", "task": contract("s1", "out.txt"),
		"files": []any{p.NewFile("in.txt", []byte("hello\n")).Wire()}}}
	m := h.call(token, "/v1/tasks", map[string]any{"to": first, "task": contract("s0", "a.txt"), "files": []any{}, "then": then})
	ids := []string{m["steps"].([]any)[0].(map[string]any)["id"].(string), m["steps"].([]any)[1].(map[string]any)["id"].(string)}
	// The first agent answers step 0, which hands step 1 to the worker.
	firstTok := map[string]string{"alice": h.alice, "mallory": h.mall}[first]
	h.call(firstTok, "/v1/tasks/"+ids[0]+"/claim", map[string]any{})
	h.call(firstTok, "/v1/tasks/"+ids[0]+"/reply", map[string]any{"note": "ok", "files": []any{p.NewFile("a.txt", []byte("a\n")).Wire()}})
	return ids[1]
}

func TestPipelineStepAuthorizesRequester(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "touch "+marker+"\necho x > out.txt")
	// alice, step 0's agent, is in From; the requester mallory is not.
	rid := h.pipelineStep(h.mall, "alice")
	h.start()
	if m := h.waitState(h.mall, rid, "declined", 10*time.Second); note(m) != noteUnauthorized {
		t.Fatalf("note = %v", note(m))
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the script ran: %v", err)
	}
}

func TestPipelineRequesterMismatchDeclined(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "touch "+marker+"\necho x > out.txt")
	rid := h.pipelineStep(h.alice, "mallory")
	// A pipeline object naming a requester other than the row's sender fails closed.
	h.rec.rewrite = func(endpoint string, resp map[string]any) {
		if endpoint == "/v1/inbox" {
			for _, v := range resp["tasks"].([]any) {
				v.(map[string]any)["pipeline"].(map[string]any)["requester"] = "mallory"
			}
		}
	}
	h.start()
	if m := h.waitState(h.alice, rid, "declined", 10*time.Second); note(m) != noteUnauthorized {
		t.Fatalf("note = %v", note(m))
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the script ran: %v", err)
	}
}

func TestPipelineJSONWrittenReadOnly(t *testing.T) {
	h := newHarness(t, `[ "$(ls -l .peerpulse/pipeline.json | cut -c1-10)" = "-r--------" ] || exit 4
cat .peerpulse/pipeline.json > out.txt`)
	rid := h.pipelineStep(h.alice, "mallory")
	h.start()
	h.waitState(h.alice, rid, "answered", 15*time.Second)
	files, err := p.CheckFiles(h.call(h.alice, "/v1/tasks/"+rid+"/result", nil)["files"])
	if err != nil || len(files) != 1 {
		t.Fatalf("result = %v %v", files, err)
	}
	v, err := p.ParseJSON(files[0].Data)
	got, _ := v.(map[string]any)
	prev, _ := got["previous"].(map[string]any)
	if err != nil || got["requester"] != "alice" || fmt.Sprint(got["step"]) != "1" || prev["agent"] != "mallory" ||
		fmt.Sprint(prev["step"]) != "0" || !p.RID.MatchString(fmt.Sprint(got["id"])) {
		t.Fatalf("pipeline.json = %s", files[0].Data)
	}
}

// syncBuf is a log sink the test can read while the supervisor writes.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// A worker whose relay reports public mode is refused with a fixed reason and claims nothing;
// another worker of the same supervisor, on a private relay, keeps serving.
func TestPublicRelayRefused(t *testing.T) {
	var logs syncBuf
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "echo run >> '"+marker+"'\necho done > out.txt")
	code, _, err := relay.MachineInvite(h.srv.DB(), "laptop2", []string{"claude"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	other := h.cfg
	other.Agent = "laptop2-claude"
	other.Token = h.call("", "/v1/join", map[string]any{"code": code})["agents"].([]any)[0].(map[string]any)["token"].(string)
	if err := SaveWorker(h.sup.Dir, other); err != nil {
		t.Fatal(err)
	}
	h.sup.Relay = func(w WorkerConfig) Relay {
		r := &recordingRelay{Relay: HTTPRelay{URL: w.URL, Token: w.Token}}
		if w.Agent == "laptop-claude" { // this one's relay says public
			r.rewrite = func(endpoint string, m map[string]any) {
				if endpoint == "/v1/doctor" {
					m["mode"] = "public"
				}
			}
		}
		return r
	}
	refused := h.send(h.alice, "t1")
	task := map[string]any{"task_id": "t2", "scope": "Write out.txt.", "allowed": []any{"Write out.txt."},
		"not_allowed": []any{"Anything else."}, "expected_files": []any{"out.txt"}}
	served := h.call(h.alice, "/v1/tasks", map[string]any{"to": "laptop2-claude", "task": task, "files": []any{}})["id"].(string)
	h.start()
	h.waitState(h.alice, served, "answered", 20*time.Second)
	time.Sleep(5 * testInterval)
	if st := h.task(refused)["state"]; st != "queued" {
		t.Fatalf("the public-relay worker's task is %v", st)
	}
	if n := lines(t, marker); n != 1 {
		t.Fatalf("%d runs, want only the private-relay worker's", n)
	}
	if !strings.Contains(logs.String(), "worker laptop-claude: "+PublicRefusal) || strings.Contains(logs.String(), "worker laptop2-claude: "+PublicRefusal) {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

// A relay that is private when the worker starts and public by the next claim: the pre-claim read
// alone must catch it.
func TestRelayTurnsPublicBeforeClaim(t *testing.T) {
	var logs syncBuf
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	marker := filepath.Join(t.TempDir(), "ran")
	h := newHarness(t, "echo run >> '"+marker+"'\necho done > out.txt")
	var doctors atomic.Int32
	h.rec.rewrite = func(endpoint string, m map[string]any) {
		if endpoint == "/v1/doctor" && doctors.Add(1) > 1 { // the first read is the start check
			m["mode"] = "public"
		}
	}
	rid := h.send(h.alice, "t1")
	h.start()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), "worker laptop-claude: "+PublicRefusal) && time.Now().Before(deadline) {
		time.Sleep(testInterval)
	}
	if !strings.Contains(logs.String(), "worker laptop-claude: "+PublicRefusal) {
		t.Fatalf("not refused; logs:\n%s", logs.String())
	}
	if st := h.task(rid)["state"]; st != "queued" {
		t.Fatalf("task is %v, want queued", st)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a run started")
	}
	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	for _, c := range h.rec.calls {
		if strings.HasSuffix(c.endpoint, "/claim") {
			t.Fatalf("claimed: %v", c.endpoint)
		}
	}
}

// While the relay's mode cannot be read, nothing is claimed; the worker is not dropped, and
// serves once the mode reads as private.
func TestUnknownRelayModeClaimsNothing(t *testing.T) {
	h := newHarness(t, "echo done > out.txt")
	var down atomic.Bool
	down.Store(true)
	h.rec.inject = func(endpoint string, _ any) error {
		if endpoint == "/v1/doctor" && down.Load() {
			return errors.New("network down")
		}
		return nil
	}
	rid := h.send(h.alice, "t1")
	h.start()
	time.Sleep(6 * testInterval)
	if st := h.task(rid)["state"]; st != "queued" {
		t.Fatalf("claimed while the mode was unknown: %v", st)
	}
	h.rec.mu.Lock()
	for _, c := range h.rec.calls {
		if strings.HasSuffix(c.endpoint, "/claim") {
			h.rec.mu.Unlock()
			t.Fatalf("claimed while the mode was unknown: %v", c.endpoint)
		}
	}
	h.rec.mu.Unlock()
	down.Store(false)
	h.waitState(h.alice, rid, "answered", 20*time.Second)
}
