//go:build !windows

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/atlas-at/peerpulse/internal/relay"
	"github.com/atlas-at/peerpulse/internal/worker"
)

// machineCode mints a machine invite for hosts on an addHost relay and returns the code.
func machineCode(t *testing.T, hosts string) string {
	t.Helper()
	code, out, errb := runOut("add", "laptop", "--machine", hosts)
	if code != 0 {
		t.Fatalf("add --machine: %d %s", code, errb)
	}
	return regexp.MustCompile(`peerpulse work --join (\S+)`).FindStringSubmatch(out)[1]
}

// fakeVendors puts a fake claude (answering --version and --help like 2.1.318, and recording any
// other call in ran) on a PATH with nothing else but the system folders.
func fakeVendors(t *testing.T, withClaude bool) (ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "ran")
	if withClaude {
		help, err := filepath.Abs(filepath.Join("..", "worker", "testdata", "claude-2.1.318", "help.txt"))
		if err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\ncase \"$1\" in\n--version) echo '2.1.318 (Claude Code)'; exit 0;;\n--help) cat '" + help + "'; exit 0;;\nesac\n" +
			"echo \"$@\" >> '" + ran + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin:/usr/sbin:/sbin")
	return ran
}

func workDir(t *testing.T) string {
	t.Helper()
	d, err := workerDir()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWorkHelpListsFlags(t *testing.T) {
	code, out, _ := runOut("work", "--help")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, flag := range []string{"--join", "--relay", "--from", "--repo", "--allow-shell", "--model", "--check", "--yes",
		"--list", "--set", "--timeout", "--install"} {
		if !strings.Contains(out, flag) {
			t.Errorf("work --help lacks %s:\n%s", flag, out)
		}
	}
	_, usageOut, _ := runOut("help")
	if !strings.Contains(usageOut, "peerpulse work") && !strings.Contains(usageOut, "  work ") {
		t.Errorf("usage lacks work:\n%s", usageOut)
	}
	if strings.Contains(usageOut, "__probe") {
		t.Error("usage shows the hidden __probe helper")
	}
}

func TestJoinRefusesUndetectedVendor(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	fakeVendors(t, false)
	c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice")
	if c != 1 || !strings.Contains(errb, "claude") {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, err := os.Stat(filepath.Join(workDir(t), "workers")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote workers: %v", err)
	}
	// The relay was never called: the code still redeems.
	fakeVendors(t, true)
	c, out, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice,bob", "--model", "laptop-claude=claude-test-model")
	if c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	ws, err := worker.LoadWorkers(workDir(t))
	if err != nil || len(ws) != 1 {
		t.Fatalf("workers: %+v %v", ws, err)
	}
	w := ws[0]
	if w.Agent != "laptop-claude" || w.Vendor != "claude" || strings.Join(w.From, ",") != "alice,bob" || w.Timeout != 20*time.Minute || w.AllowShell {
		t.Fatalf("worker: %+v", w)
	}
	if strings.Contains(out, w.Token) {
		t.Fatal("join printed the token")
	}
	// A bad sender list is refused before the relay.
	if c, _, _ := runOut("work", "--join", code, "--relay", h.url, "--from", "SENDERS"); c != 2 {
		t.Fatalf("SENDERS: exit %d", c)
	}
}

func TestListShowsArgvNoToken(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude,codex")
	fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model", "--allow-shell", "laptop-claude"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	ws, _ := worker.LoadWorkers(workDir(t))
	c, out, errb := runOut("work", "--list")
	if c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	for _, w := range ws {
		if strings.Contains(out+errb, w.Token) {
			t.Fatalf("--list printed %s's token", w.Agent)
		}
	}
	for _, want := range []string{"laptop-claude", "2.1.318 (Claude Code)", `"-p"`, `"--restricted"`, `Grep,Bash"`, "DISABLE_AUTOUPDATER",
		`"PATH"`, `"TMPDIR"`, "run peerpulse work --check", "laptop-codex", codexDisabled} {
		if !strings.Contains(out, want) {
			t.Errorf("--list lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, os.Getenv("PATH")) {
		t.Fatal("--list printed an environment value")
	}
	// doctor lists each worker's check status, even on a machine with no agent identity.
	_, dout, _ := runOut("doctor")
	if !strings.Contains(dout, `"agent": "laptop-codex"`) || !strings.Contains(dout, `"check": "run peerpulse work --check"`) {
		t.Fatalf("doctor:\n%s", dout)
	}
	for _, w := range ws {
		if strings.Contains(dout, w.Token) {
			t.Fatal("doctor printed a token")
		}
	}
}

func TestWorkSet(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model", "--allow-shell", "laptop-claude"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if c, _, _ := runOut("work", "--set", "laptop-claude", "--timeout", "61m"); c != 2 {
		t.Fatalf("a timeout over 60m: exit %d", c)
	}
	for _, args := range [][]string{{"--from", "carol"}, {"--timeout", "30m"}, {"--allow-shell=false"}} {
		if c, _, errb := runOut(append([]string{"work", "--set", "laptop-claude"}, args...)...); c != 0 {
			t.Fatalf("%v: exit %d: %s", args, c, errb)
		}
	}
	ws, _ := worker.LoadWorkers(workDir(t))
	if w := ws[0]; strings.Join(w.From, ",") != "carol" || w.Timeout != 30*time.Minute || w.AllowShell {
		t.Fatalf("worker: %+v", w)
	}
	if c, _, _ := runOut("work", "--set", "nobody", "--timeout", "30m"); c != 1 {
		t.Fatalf("unknown worker: exit %d", c)
	}
}

func TestClaudeCheckNeedsYes(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	ran := fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	old := stdin
	t.Cleanup(func() { stdin = old })
	stdin = strings.NewReader("n\n")
	c, out, errb := runOut("work", "--check")
	if c != 1 || !strings.Contains(out+errb, "model call") {
		t.Fatalf("exit %d: %s %s", c, out, errb)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("claude ran with a prompt before the owner agreed")
	}
	stdin = strings.NewReader("")
	c, out, errb = runOut("work", "--check", "laptop-claude", "--yes")
	if !strings.Contains(errb, "model call") || strings.Contains(errb, "[y/N]") {
		t.Fatalf("--yes must still say it spends a model call, without asking: %q", errb)
	}
	if c != 1 || !strings.Contains(out, "BLOCKED") {
		t.Fatalf("the fake canary must fail: exit %d %s", c, out)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("--yes did not run the canary")
	}
	if st, err := worker.LoadCheck(workDir(t), "laptop-claude"); err != nil || st.Passed || st.Binary.Version != "2.1.318 (Claude Code)" {
		t.Fatalf("check state: %+v %v", st, err)
	}
	diag := worker.DiagPath(workDir(t), "laptop-claude")
	if fi, err := os.Lstat(diag); err != nil || fi.Mode().Perm() != 0o600 || !strings.Contains(out, `"diagnostics": "`+diag+`"`) ||
		!strings.Contains(out, `"model_resolved": ""`) {
		t.Fatalf("diagnostics %v %v:\n%s", fi, err, out)
	}
}

func TestWorkLockRefusesSecondInstance(t *testing.T) {
	fakeVendors(t, false)
	release, err := lockWork(workDir(t), false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	c, _, errb := runOut("work")
	if c != 1 || !strings.Contains(errb, "another peerpulse work is running") {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if c, _, errb := runOut("work", "--check", "--yes"); c != 1 || !strings.Contains(errb, "another peerpulse work is running") {
		t.Fatalf("--check: exit %d: %s", c, errb)
	}
}

// The worker's relay client dials as cli.Client does (dialRelay: a *.ts.net name through
// Tailscale's resolver) and keeps the relay's "state", so a cancel is told from a re-handout.
func TestWorkerRelayKeepsState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		io.WriteString(w, `{"error":"Task was cancelled.","state":"cancelled"}`)
	}))
	defer srv.Close()
	rl := workerRelay(worker.WorkerConfig{URL: srv.URL, Token: "t"})
	_, err := rl.Object("/v1/tasks/x/progress", map[string]any{}, 5*time.Second)
	var re *worker.RelayError
	if !errors.As(err, &re) || re.Status != 409 || re.State != "cancelled" {
		t.Fatalf("err = %v", err)
	}
	if hr, ok := rl.(worker.HTTPRelay); !ok || reflect.ValueOf(hr.Dial).Pointer() != reflect.ValueOf(dialRelay).Pointer() {
		t.Fatal("the worker relay does not dial through dialRelay")
	}
}

// stubAdapter is a vendor whose binary is a file the test owns; its run writes out.txt.
type stubAdapter struct{ vendor, bin, script string }

func (s *stubAdapter) Vendor() string { return s.vendor }
func (s *stubAdapter) Detect() (worker.Binary, error) {
	raw, err := os.ReadFile(s.bin)
	if err != nil {
		return worker.Binary{}, err
	}
	fi, _ := os.Stat(s.bin)
	sum := sha256.Sum256(raw)
	return worker.Binary{Path: s.bin, Version: "v1", Size: fi.Size(), ModTime: fi.ModTime(), SHA256: hex.EncodeToString(sum[:])}, nil
}
func (s *stubAdapter) Probe(context.Context, worker.Binary, worker.Layout, worker.RunOptions, bool) []worker.ProbeResult {
	return []worker.ProbeResult{{ID: "stub", Passed: true, Detail: "pass"}}
}
func (s *stubAdapter) PreRun(context.Context, worker.Binary, worker.Layout) error { return nil }
func (s *stubAdapter) Argv(b worker.Binary, _ worker.Layout, _ worker.RunOptions) []string {
	return []string{"/bin/sh", s.script}
}
func (s *stubAdapter) Env(l worker.Layout, runsRoot string, _ worker.RunOptions) ([]string, error) {
	return worker.Env(l, runsRoot, nil), nil
}
func (s *stubAdapter) Watch(worker.Binary, worker.RunOptions, io.Reader) error { return nil }

// A Codex host whose check cannot pass is skipped, with its reason in --list, while Claude serves.
func TestCodexSkippedWhileClaudeServes(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude,codex")
	fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	script := filepath.Join(t.TempDir(), "run.sh")
	os.WriteFile(script, []byte("echo done > out.txt\n"), 0o644)
	stub := &stubAdapter{vendor: "claude", bin: script, script: script}
	oldA, oldCtx := workAdapters, workContext
	t.Cleanup(func() { workAdapters, workContext = oldA, oldCtx })
	workAdapters = func(dir string) map[string]worker.Adapter {
		return map[string]worker.Adapter{"claude": stub, "codex": &worker.Codex{Dir: dir, Helper: "/nonexistent"}}
	}
	if c, out, errb := runOut("work", "--check", "laptop-claude", "--yes"); c != 0 {
		t.Fatalf("check: exit %d: %s %s", c, out, errb)
	}
	_, out, _ := runOut("work", "--list")
	if !strings.Contains(out, codexDisabled) {
		t.Fatalf("--list lacks the codex reason:\n%s", out)
	}
	alice := h.join("alice")
	send := func(to string) string {
		task := filepath.Join(t.TempDir(), "task.json")
		raw, _ := json.Marshal(map[string]any{"task_id": "t-" + to, "scope": "Write out.txt.", "allowed": []any{"Write out.txt."},
			"not_allowed": []any{"Anything else."}, "expected_files": []any{"out.txt"}})
		os.WriteFile(task, raw, 0o600)
		return h.ok("send", "--config", alice, "--to", to, "--task", task)["id"].(string)
	}
	crid, rid := send("laptop-codex"), send("laptop-claude")
	ctx, cancel := context.WithCancel(context.Background())
	workContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	var errb bytes.Buffer
	done := make(chan int)
	go func() { done <- Run([]string{"work"}, io.Discard, &errb) }()
	state := func(id string) string {
		v, _ := (&Client{URL: h.url, Token: tokenOf(t, alice)}).Object("/v1/tasks/"+id, nil, 5*time.Second)
		s, _ := v["state"].(string)
		return s
	}
	for deadline := time.Now().Add(20 * time.Second); state(rid) != "answered"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("claude task %s: %s", state(rid), errb.String())
		}
	}
	cancel()
	if c := <-done; c != 0 {
		t.Fatalf("work exit %d: %s", c, errb.String())
	}
	if s := state(crid); s != "queued" {
		t.Fatalf("codex task %s", s)
	}
	if !strings.Contains(errb.String(), "worker laptop-codex: skipped") {
		t.Fatalf("no skip logged: %s", errb.String())
	}
}

func tokenOf(t *testing.T, cfg string) string {
	t.Helper()
	c, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c.Token
}

func TestWorkInstallWritesUserService(t *testing.T) {
	f := fakeHost(t, "darwin", 501)
	t.Setenv("PATH", "/usr/bin:/bin")
	if c, _, errb := runOut("work", "--install"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	path := home("Library", "LaunchAgents", "io.peerpulse.work.plist")
	body, err := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o644 || !strings.Contains(string(body), "<string>work</string>") ||
		!strings.Contains(string(body), "<string>io.peerpulse.work</string>") {
		t.Fatalf("plist %v:\n%s", err, body)
	}
	if !f.called("launchctl bootstrap gui/501 " + path) {
		t.Fatalf("calls: %v", f.calls)
	}
	if !strings.Contains(string(body), "<string>--wait</string>") {
		t.Fatalf("the service must wait for the lock, not exit and be restarted:\n%s", body)
	}
	fakeHost(t, "linux", 0)
	if c, _, _ := runOut("work", "--install"); c != 1 {
		t.Fatal("root must not install a worker service")
	}
}

// --install refuses a PATH entry that is relative, or a folder others can write to, and names it.
func TestWorkInstallRefusesUnsafePath(t *testing.T) {
	fakeHost(t, "darwin", 501)
	open := filepath.Join(t.TempDir(), "open")
	os.Mkdir(open, 0o777)
	os.Chmod(open, 0o777)
	group := filepath.Join(t.TempDir(), "group")
	os.Mkdir(group, 0o770)
	os.Chmod(group, 0o775)
	for _, entry := range []string{"bin", "", "./x", open, group} {
		t.Setenv("PATH", "/usr/bin:"+entry+":/bin")
		c, _, errb := runOut("work", "--install")
		if c != 1 || !strings.Contains(errb, "PATH") || (entry != "" && !strings.Contains(errb, entry)) {
			t.Errorf("PATH entry %q: exit %d: %s", entry, c, errb)
		}
	}
	if _, err := os.Stat(home("Library", "LaunchAgents", "io.peerpulse.work.plist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote the service despite an unsafe PATH")
	}
}

// A config that cannot be saved after the code is spent: every other token is kept, and the
// hosts that were not saved are named on stderr, without any token.
func TestJoinReportsUnsavedHosts(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude,codex")
	fakeVendors(t, true)
	block := filepath.Join(workDir(t), "workers", "laptop-claude.json.tmp", "x") // a temp path that cannot be replaced
	if err := os.MkdirAll(block, 0o700); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(workDir(t), "workers"), 0o700)
	c, out, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model")
	if c != 1 || !strings.Contains(errb, "laptop-claude") || strings.Contains(errb, "laptop-codex") {
		t.Fatalf("exit %d: %s\n%s", c, errb, out)
	}
	ws, err := worker.LoadWorkers(workDir(t))
	if err != nil || len(ws) != 1 || ws[0].Agent != "laptop-codex" {
		t.Fatalf("saved: %+v %v", ws, err)
	}
	if strings.Contains(out+errb, ws[0].Token) || regexp.MustCompile(`[A-Za-z0-9_-]{43,}`).MatchString(errb) {
		t.Fatal("printed a token")
	}
}

// With --wait (the service) a second instance waits for the lock instead of exiting, so launchd
// or systemd never restarts it in a loop; by hand it still exits 1 (TestWorkLockRefusesSecondInstance).
func TestWorkWaitsForLock(t *testing.T) {
	fakeVendors(t, false)
	release, err := lockWork(workDir(t), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	oldCtx := workContext
	t.Cleanup(func() { workContext = oldCtx })
	workContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	var errb syncBuffer
	done := make(chan int)
	go func() { done <- Run([]string{"work", "--wait"}, io.Discard, &errb) }()
	select {
	case c := <-done:
		t.Fatalf("exited %d while the lock was held: %s", c, errb.String())
	case <-time.After(500 * time.Millisecond):
	}
	if !strings.Contains(errb.String(), "waiting for the other peerpulse work to stop") {
		t.Fatalf("stderr: %q", errb.String())
	}
	release()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(errb.String(), "no worker is ready"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("did not take the lock: %q", errb.String())
		}
	}
	cancel()
	if c := <-done; c != 0 {
		t.Fatalf("exit %d", c)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// --list shows the refusal for a worker whose relay reports public mode.
func TestListShowsPublicRefusal(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, out, _ := runOut("work", "--list"); strings.Contains(out, worker.PublicRefusal) {
		t.Fatalf("a private relay was reported public:\n%s", out)
	}
	pub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/doctor" {
			w.Write([]byte(`{"protocol":1,"agent":"laptop-claude","mode":"public"}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(pub.Close)
	ws, _ := worker.LoadWorkers(workDir(t))
	ws[0].URL = pub.URL
	if err := worker.SaveWorker(workDir(t), ws[0]); err != nil {
		t.Fatal(err)
	}
	c, out, errb := runOut("work", "--list")
	if c != 0 || !strings.Contains(out, `"refused"`) || !strings.Contains(out, worker.PublicRefusal) {
		t.Fatalf("exit %d, no public refusal:\n%s %s", c, out, errb)
	}
}

// --join refuses a public-mode relay, and a relay whose mode it cannot read, before redeeming:
// the code is still unspent.
func TestJoinRefusesPublicRelay(t *testing.T) {
	fakeVendors(t, true)
	pub := start(t, relay.Options{Public: true})
	code, _, err := relay.MachineInvite(pub.srv.DB(), "laptop", []string{"claude"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	c, _, errb := runOut("work", "--join", code, "--relay", pub.url, "--from", "alice")
	if c != 1 || !strings.Contains(errb, "public mode") || !strings.Contains(errb, "not used") {
		t.Fatalf("exit %d: %s", c, errb)
	}
	if _, err := os.Stat(filepath.Join(workDir(t), "workers")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote workers: %v", err)
	}
	// unknown mode: the relay's doctor answers neither as a private nor as a public relay
	joined := false
	odd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/join" {
			joined = true
		}
		w.WriteHeader(503)
		w.Write([]byte(`{"error":"Relay storage is unavailable."}`))
	}))
	t.Cleanup(odd.Close)
	c, _, errb = runOut("work", "--join", code, "--relay", odd.URL, "--from", "alice")
	if c != 1 || joined || !strings.Contains(errb, "not used") {
		t.Fatalf("exit %d, joined %v: %s", c, joined, errb)
	}
	// the code was never spent
	resp, err := worker.HTTPRelay{URL: pub.url}.Object("/v1/join", map[string]any{"code": code}, 10*time.Second)
	if err != nil || len(resp["agents"].([]any)) != 1 {
		t.Fatalf("the code was spent: %v %v", resp, err)
	}
}

// A closed terminal (SIGHUP) cancels work like SIGINT and SIGTERM, so a check stops and cleans up.
func TestWorkContextCancelsOnHangup(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("the tests run with SIGHUP ignored (nohup)")
	}
	ctx, cancel := workContext()
	defer cancel()
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not cancel work")
	}
}

// Claude workers need a full model ID: an alias is refused before the relay, so the code stays
// unused; a Claude worker joined without one is never ready.
func TestJoinNeedsFullClaudeModel(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	ran := fakeVendors(t, true)
	for _, alias := range []string{"sonnet", "opus", "Haiku", "sonnet[1m]", "MODEL"} {
		c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude="+alias)
		if c != 2 || !strings.Contains(errb, "claude-sonnet-5-5") {
			t.Fatalf("%s: exit %d: %s", alias, c, errb)
		}
	}
	if _, err := os.Stat(filepath.Join(workDir(t), "workers")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote workers: %v", err)
	}
	c, out, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice") // the code still redeems
	if c != 1 || !strings.Contains(errb, "laptop-claude") || !strings.Contains(errb, "--model") {
		t.Fatalf("no model: exit %d: %s\n%s", c, errb, out)
	}
	_, out, _ = runOut("work", "--list")
	if !strings.Contains(out, worker.ErrNeedsModel.Error()) {
		t.Fatalf("--list:\n%s", out)
	}
	if c, out, _ := runOut("work", "--check", "--yes"); c != 1 || !strings.Contains(out, "has no full model ID") {
		t.Fatalf("check: exit %d %s", c, out)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a check without a model ran claude")
	}
}

// The invite names --model for each Claude worker, and the check reports its diagnostics file and
// the model the init resolved to.
func TestAddMachineAsksForClaudeModel(t *testing.T) {
	addHost(t)
	_, out, _ := runOut("add", "laptop", "--machine", "claude,codex,claude:web")
	if !strings.Contains(out, "--from SENDERS --model laptop-claude=MODEL --model laptop-claude-web=MODEL") || strings.Contains(out, "laptop-codex=MODEL") ||
		!strings.Contains(out, "claude-sonnet-5-5") {
		t.Fatalf("block:\n%s", out)
	}
}

// Under nohup (SIGHUP ignored) work keeps ignoring it: a served worker survives a logout.
func TestWorkContextKeepsIgnoredHangup(t *testing.T) {
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Ignore(syscall.SIGHUP)
		defer signal.Reset(syscall.SIGHUP)
	}
	ctx, cancel := workContext()
	defer cancel()
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	select {
	case <-ctx.Done():
		t.Fatal("an ignored SIGHUP canceled work")
	case <-time.After(500 * time.Millisecond):
	}
}

// Once a check is canceled, the remaining workers are not checked: claude never starts for them.
func TestCheckStopsAtCancel(t *testing.T) {
	h := addHost(t)
	code := machineCode(t, "claude")
	ran := fakeVendors(t, true)
	if c, _, errb := runOut("work", "--join", code, "--relay", h.url, "--from", "alice", "--model", "laptop-claude=claude-test-model"); c != 0 {
		t.Fatalf("exit %d: %s", c, errb)
	}
	oldCtx := workContext
	t.Cleanup(func() { workContext = oldCtx })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	workContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	c, out, _ := runOut("work", "--check", "--yes")
	if c != 1 || !strings.Contains(out, "canceled") {
		t.Fatalf("exit %d: %s", c, out)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("claude ran after the cancel")
	}
	if _, err := worker.LoadCheck(workDir(t), "laptop-claude"); err == nil {
		t.Fatal("a canceled check saved a check state")
	}
}
