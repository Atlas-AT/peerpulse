package cli

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/atlas-at/peerpulse/internal/relay"
)

const (
	ourEntry      = `{"TCP":{"443":{"HTTPS":true}},"Web":{"relay.your-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787"}}}}}`
	otherApp443   = `{"TCP":{"443":{"HTTPS":true}},"Web":{"relay.your-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}`
	statusRunning = `{"BackendState":"Running","CertDomains":["relay.your-tailnet.ts.net"],"Self":{"DNSName":"relay.your-tailnet.ts.net.","TailscaleIPs":["192.0.2.10"]}}`
	wantPolicy    = `Optional. Tailscale's default policy already lets your own devices reach the relay.
Only if you have restricted your tailnet policy, allow agents to reach it (PeerPulse never edits the policy):
  "tagOwners": {"tag:agent": ["autogroup:admin"], "tag:relay": ["autogroup:admin"]},
  "grants":    [{"src": ["tag:agent"], "dst": ["tag:relay"], "ip": ["tcp:443"]}]
Tags, unlike machine names, keep working when a vendor replaces an agent's machine.
Do not tag a personal computer unless you know what tagging changes for it.`
)

type reply struct {
	out string
	err error
}

// fakeRunner records every command and answers from canned replies keyed by the full command line.
type fakeRunner struct {
	calls   []string
	replies map[string]reply
	missing map[string]bool
}

func (f *fakeRunner) Run(name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, line)
	r := f.replies[line]
	return r.out, r.err
}

func (f *fakeRunner) RunTimeout(_ time.Duration, name string, args ...string) (string, error) {
	return f.Run(name, args...)
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if f.missing[name] {
		return "", errors.New("not found")
	}
	return name, nil
}

func (f *fakeRunner) called(line string) bool {
	for _, c := range f.calls {
		if c == line {
			return true
		}
	}
	return false
}

// fakeHost stubs the machine: OS, user, home folder, Tailscale, the port probe and the healthz fetch.
func fakeHost(t *testing.T, system string, uid int) *fakeRunner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("init manages systemd and launchd services; Windows has neither")
	}
	f := &fakeRunner{replies: map[string]reply{
		"tailscale status --json":       {out: statusRunning},
		"tailscale serve status --json": {out: "{}"},
	}, missing: map[string]bool{}}
	oldRun, oldOS, oldUID, oldFree, oldHealth, oldWait := run, goos, euid, portFree, fetchHealth, healthWait
	oldExists, oldRoot, oldProbe := fileExists, systemRoot, probePublic
	t.Cleanup(func() {
		run, goos, euid, portFree, fetchHealth, healthWait = oldRun, oldOS, oldUID, oldFree, oldHealth, oldWait
		fileExists, systemRoot, probePublic = oldExists, oldRoot, oldProbe
	})
	probePublic = func(string) error { return nil }
	fileExists = func(string) bool { return false }
	run, goos, euid = f, system, func() int { return uid }
	portFree = func(string) bool { return true }
	fetchHealth = func(string) error { return nil }
	healthWait = 0
	setHome(t, t.TempDir())
	t.Setenv("USER", "owner")
	return f
}

func home(parts ...string) string {
	return filepath.Join(append([]string{os.Getenv("HOME")}, parts...)...)
}

func readHostState(t *testing.T) *hostState {
	t.Helper()
	st, err := loadHostState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestInitPrivateRunsServe(t *testing.T) {
	f := fakeHost(t, "darwin", 501)
	code, out, errb := runOut("init")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	plist := home("Library", "LaunchAgents", "io.peerpulse.relay.plist")
	for _, want := range []string{
		"tailscale serve --bg --https=443 http://127.0.0.1:8787",
		"launchctl bootout gui/501/io.peerpulse.relay",
		"launchctl bootstrap gui/501 " + plist,
	} {
		if !f.called(want) {
			t.Fatalf("missing call %q in %v", want, f.calls)
		}
	}
	body, _ := os.ReadFile(plist)
	db := home("Library", "Application Support", "peerpulse", "relay.sqlite3")
	for _, want := range []string{"<key>KeepAlive</key>", "<key>RunAtLoad</key>", "<string>serve</string>",
		"<string>" + db + "</string>", "<string>8787</string>"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("plist lacks %q:\n%s", want, body)
		}
	}
	if info, err := os.Stat(filepath.Dir(db)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("data folder: %v %v", info, err)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatal(err)
	}
	st := readHostState(t)
	if st.Mode != "private" || st.URL != "https://relay.your-tailnet.ts.net" || st.PublishedPort != 443 ||
		st.RelayPort != 8787 || st.DB != db || st.Service != "launchd" {
		t.Fatalf("host state: %+v", st)
	}
	for _, want := range []string{"https://relay.your-tailnet.ts.net", wantPolicy, "Next: peerpulse add NAME"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestInitFallsBackTo8443(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale serve status --json"] = reply{out: `{"TCP":{"443":{"HTTPS":true}}}`}
	f.replies["loginctl enable-linger owner"] = reply{"Access denied", errors.New("exit status 1")}
	code, out, errb := runOut("init")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if !f.called("tailscale serve --bg --https=8443 http://127.0.0.1:8787") {
		t.Fatalf("calls: %v", f.calls)
	}
	if st := readHostState(t); st.PublishedPort != 8443 || st.URL != "https://relay.your-tailnet.ts.net:8443" {
		t.Fatalf("host state: %+v", st)
	}
	if !strings.Contains(out, `"tcp:8443"`) || !strings.Contains(out, "sudo loginctl enable-linger owner") {
		t.Fatalf("output: %s", out)
	}
	// the tailnet address itself is busy on 443 too: the probe alone moves to 8443
	f = fakeHost(t, "linux", 1000)
	portFree = func(addr string) bool { return addr != "192.0.2.10:443" }
	if code, _, errb := runOut("init"); code != 0 || !f.called("tailscale serve --bg --https=8443 http://127.0.0.1:8787") {
		t.Fatalf("exit %d %s: %v", code, errb, f.calls)
	}
	// both taken: stop and ask for --port
	f = fakeHost(t, "linux", 1000)
	portFree = func(string) bool { return false }
	if code, _, errb := runOut("init"); code != 1 || !strings.Contains(errb, "--port") {
		t.Fatalf("exit %d: %s", code, errb)
	}
}

func TestInitKeepsOtherServeEntries(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale serve status --json"] = reply{out: `{"TCP":{"443":{"HTTPS":true},"10000":{"HTTPS":true}},
		"Web":{"relay.your-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}`}
	if code, out, errb := runOut("init"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	port := regexp.MustCompile(`--(https|http|tcp|tls-terminated-tcp|set-path)=?(\S*)`)
	for _, c := range f.calls {
		if strings.Contains(c, "reset") || strings.Contains(c, " off") {
			t.Fatalf("touched other entries: %q", c)
		}
		for _, m := range port.FindAllStringSubmatch(c, -1) {
			if m[1] != "https" || m[2] != "8443" {
				t.Fatalf("named another port: %q", c)
			}
		}
	}
	// --port on a port another app holds is refused
	f = fakeHost(t, "linux", 1000)
	f.replies["tailscale serve status --json"] = reply{out: `{"TCP":{"10000":{"HTTPS":true}}}`}
	if code, _, errb := runOut("init", "--port", "10000"); code != 1 || !strings.Contains(errb, "10000") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "tailscale serve --bg") {
			t.Fatalf("published over another app: %v", f.calls)
		}
	}
	// host.json says 443 was ours, but the owner has since given 443 to another app
	f = fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["tailscale serve status --json"] = reply{out: otherApp443}
	f.calls = nil
	if code, _, errb := runOut("init"); code != 0 || f.called("tailscale serve --bg --https=443 http://127.0.0.1:8787") ||
		!f.called("tailscale serve --bg --https=8443 http://127.0.0.1:8787") {
		t.Fatalf("exit %d %s: %v", code, errb, f.calls)
	}
	if code, _, errb := runOut("init", "--port", "443"); code != 1 || !strings.Contains(errb, "443") {
		t.Fatalf("--port 443 over another app: exit %d %s", code, errb)
	}
}

func TestPortProbeOnlyCountsAddressInUse(t *testing.T) {
	op := func(errno syscall.Errno) error {
		return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
	}
	if !inUse(op(syscall.EADDRINUSE)) {
		t.Fatal("EADDRINUSE not counted as in use")
	}
	for _, errno := range []syscall.Errno{syscall.EACCES, syscall.EADDRNOTAVAIL} {
		if inUse(op(errno)) {
			t.Fatalf("%v counted as in use", errno)
		}
	}
	if inUse(nil) {
		t.Fatal("nil counted as in use")
	}
}

func TestInitFindsMacAppTailscale(t *testing.T) {
	const app = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"
	f := fakeHost(t, "darwin", 501)
	f.missing["tailscale"] = true
	fileExists = func(path string) bool { return path == app }
	f.replies[app+" status --json"] = reply{out: statusRunning}
	f.replies[app+" serve status --json"] = reply{out: "{}"}
	if code, out, errb := runOut("init"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "tailscale ") {
			t.Fatalf("called tailscale from PATH: %v", f.calls)
		}
	}
	if !f.called(app + " serve --bg --https=443 http://127.0.0.1:8787") {
		t.Fatalf("calls: %v", f.calls)
	}
	f.replies["launchctl print gui/501/io.peerpulse.relay"] = reply{out: "state = running"}
	f.replies[app+" serve status --json"] = reply{out: ourEntry}
	(&harness{t: t}).run(0, "doctor", "--host")
	// the app is not there either: still the not-installed message
	f = fakeHost(t, "darwin", 501)
	f.missing["tailscale"] = true
	if code, _, errb := runOut("init"); code != 1 || !strings.Contains(errb, "Tailscale is not installed on this machine.") {
		t.Fatalf("exit %d: %s", code, errb)
	}
}

func TestRootInstallCopiesBinary(t *testing.T) {
	fakeHost(t, "linux", 0)
	systemRoot = t.TempDir()
	copied := filepath.Join(systemRoot, "usr", "local", "bin", "peerpulse")
	code, out, errb := runOut("init", "--print")
	if code != 0 || !strings.Contains(out, "Would copy ") || !strings.Contains(out, "ExecStart="+copied+" serve") {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if _, err := os.Stat(copied); err == nil {
		t.Fatal("--print copied the binary")
	}
	if code, out, errb := runOut("init"); code != 0 || !strings.Contains(out, copied) {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	self, _ := os.Executable()
	want, _ := os.ReadFile(self)
	got, _ := os.ReadFile(copied)
	if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0o755 || string(got) != string(want) {
		t.Fatalf("copy: %v %v", info, err)
	}
	unit, _ := os.ReadFile(filepath.Join(systemRoot, "etc", "systemd", "system", "peerpulse-relay.service"))
	if !strings.Contains(string(unit), "ExecStart="+copied+" serve --db "+filepath.Join(systemRoot, "var", "lib", "peerpulse", "relay.sqlite3")) {
		t.Fatalf("unit:\n%s", unit)
	}
}

func TestInitStopsWithoutTailscale(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.missing["tailscale"] = true
	code, _, errb := runOut("init")
	if code != 1 || !strings.Contains(errb, "Tailscale is not installed on this machine. Install it from https://tailscale.com/download, sign in, then run peerpulse init again.") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if entries, _ := os.ReadDir(home()); len(entries) != 0 || len(f.calls) != 0 {
		t.Fatalf("wrote %v, ran %v", entries, f.calls)
	}
}

func TestInitStopsWhenLoggedOut(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale status --json"] = reply{out: `{"BackendState":"NeedsLogin","Self":{"DNSName":""}}`}
	code, _, errb := runOut("init")
	if code != 1 || !strings.Contains(errb, "NeedsLogin") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if entries, _ := os.ReadDir(home()); len(entries) != 0 || len(f.calls) != 1 {
		t.Fatalf("wrote %v, ran %v", entries, f.calls)
	}
}

func TestInitPrintRunsNothing(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	code, out, errb := runOut("init", "--print")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	for _, c := range f.calls {
		if c != "tailscale status --json" && c != "tailscale serve status --json" {
			t.Fatalf("ran %q", c)
		}
	}
	if entries, _ := os.ReadDir(home()); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
	unit := home(".config", "systemd", "user", "peerpulse-relay.service")
	for _, want := range []string{unit, "ExecStart=", "systemctl --user daemon-reload", "systemctl --user enable --now peerpulse-relay",
		"loginctl enable-linger owner", "tailscale serve --bg --https=443 http://127.0.0.1:8787",
		filepath.Join(home(".local", "share", "peerpulse"), "host.json")} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestInitTwiceIsSafe(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, out, errb := runOut("init"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	path, _ := hostStatePath()
	first, _ := os.ReadFile(path)
	st := readHostState(t)
	db, err := relay.OpenStore(st.DB)
	if err != nil {
		t.Fatal(err)
	}
	relay.AddAgent(db, "alice", strings.Repeat("a", 64))
	db.Close()
	unit := home(".config", "systemd", "user", "peerpulse-relay.service")
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	os.Chtimes(unit, old, old)
	// our own entry now holds 443; the second run must keep it, not move to 8443
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	f.calls = nil
	if code, out, errb := runOut("init"); code != 0 {
		t.Fatalf("second run exit %d: %s %s", code, out, errb)
	}
	if again, _ := os.ReadFile(path); string(again) != string(first) {
		t.Fatalf("host.json changed:\n%s\n%s", first, again)
	}
	if !f.called("tailscale serve --bg --https=443 http://127.0.0.1:8787") || !f.called("systemctl --user enable --now peerpulse-relay") {
		t.Fatalf("calls: %v", f.calls)
	}
	if info, _ := os.Stat(unit); !info.ModTime().Equal(old) {
		t.Fatalf("unchanged unit was rewritten: %v", f.calls)
	}
	// an upgraded binary behind an unchanged unit only takes effect on a restart
	inOrder(t, f, "systemctl --user enable --now peerpulse-relay", "systemctl --user restart peerpulse-relay")
	// a changed unit is rewritten and the running service restarted onto it
	if code, _, errb := runOut("init", "--relay-port", "9000"); code != 0 || !f.called("systemctl --user restart peerpulse-relay") {
		t.Fatalf("exit %d %s: %v", code, errb, f.calls)
	}
	if body, _ := os.ReadFile(unit); !strings.Contains(string(body), "--port 9000") {
		t.Fatalf("unit: %s", body)
	}
	db, _ = relay.OpenStore(st.DB)
	defer db.Close()
	if agents, _ := relay.Agents(db); len(agents) != 1 || agents[0].Name != "alice" {
		t.Fatalf("database was recreated: %v", agents)
	}
}

func TestInitDirLegacyStillWorks(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	dir := filepath.Join(t.TempDir(), "kit")
	if code, out, errb := runOut("init", "--dir", dir, "--agents", "a", "b"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, ","); got != "agent-a.json,agent-b.json,relay.sqlite3,task.json" {
		t.Fatalf("files: %s", got)
	}
	if len(f.calls) != 0 {
		t.Fatalf("legacy init ran %v", f.calls)
	}
}

func TestUnitFileRootUsesDynamicUser(t *testing.T) {
	fakeHost(t, "linux", 0)
	code, out, errb := runOut("init", "--print")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	for _, want := range []string{"/etc/systemd/system/peerpulse-relay.service", "DynamicUser=yes", "StateDirectory=peerpulse",
		"serve --db /var/lib/peerpulse/relay.sqlite3 --port 8787", "WantedBy=multi-user.target",
		"systemctl daemon-reload", "systemctl enable --now peerpulse-relay", "systemctl restart peerpulse-relay"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "--user") || strings.Contains(out, "loginctl") {
		t.Fatalf("root install used per-user commands:\n%s", out)
	}
	if d, _ := dataDir(); d != "/var/lib/peerpulse" {
		t.Fatalf("root data dir %s", d)
	}
}

func TestInitNoServe(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	var asked string
	fetchHealth = func(url string) error { asked = url; return nil }
	if code, out, errb := runOut("init", "--no-serve", "--relay-port", "9000"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	for _, c := range f.calls {
		if strings.Contains(c, "serve") && c != "tailscale status --json" && c != "tailscale serve status --json" {
			t.Fatalf("published: %v", f.calls)
		}
	}
	if !f.called("systemctl --user enable --now peerpulse-relay") {
		t.Fatalf("service not started: %v", f.calls)
	}
	if st := readHostState(t); st.Mode != "local" || st.URL != "http://127.0.0.1:9000" || st.PublishedPort != 0 || asked != st.URL {
		t.Fatalf("host state: %+v, health asked at %q", st, asked)
	}
	// a service that never answers is a failure, not "started"
	fetchHealth = func(string) error { return errors.New("no answer") }
	code, out, errb := runOut("init", "--no-serve", "--relay-port", "9000")
	if code != 1 || !strings.Contains(errb, "the relay did not answer at http://127.0.0.1:9000") || strings.Contains(errb, "tailnet") || strings.Contains(out, "Next:") {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
}

func TestInitHealthFailureKeepsState(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	fetchHealth = func(string) error { return errors.New("no answer") }
	code, _, errb := runOut("init")
	if code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{wantTLS, wantConnect, "If HTTPS certificates are off, turn them on under DNS in the Tailscale admin console."} {
		if !strings.Contains(errb, want) {
			t.Fatalf("stderr lacks %q:\n%s", want, errb)
		}
	}
	if st := readHostState(t); st.Mode != "private" || !f.called("tailscale serve --bg --https=443 http://127.0.0.1:8787") {
		t.Fatalf("state %+v calls %v", st, f.calls)
	}
}

func TestDoctorHostReportsStoppedService(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["systemctl --user is-active peerpulse-relay"] = reply{"inactive\n", errors.New("exit status 3")}
	h := &harness{t: t}
	out := h.run(1, "doctor", "--host")
	checks := out["checks"].([]any)
	last := checks[len(checks)-1].(map[string]any)
	if out["ok"] != false || out["mode"] != "private" || len(checks) != 2 || last["name"] != "service" ||
		last["ok"] != false || last["detail"] != "inactive" || last["fix"] == nil {
		t.Fatalf("output: %v", out)
	}
	// running: every check passes, in order
	f.replies["systemctl --user is-active peerpulse-relay"] = reply{out: "active\n"}
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	out = h.run(0, "doctor", "--host")
	var names []string
	for _, c := range out["checks"].([]any) {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	if got := strings.Join(names, ","); out["ok"] != true || got != "host-state,service,publish,published-address" {
		t.Fatalf("output: %v", out)
	}
	// published entry gone, or 443 now proxies to another app
	for _, status := range []string{"{}", otherApp443} {
		f.replies["tailscale serve status --json"] = reply{out: status}
		out = h.run(1, "doctor", "--host")
		if checks := out["checks"].([]any); checks[len(checks)-1].(map[string]any)["name"] != "publish" {
			t.Fatalf("output: %v", out)
		}
	}
}

func TestDoctorHostWithoutInit(t *testing.T) {
	fakeHost(t, "linux", 1000)
	out := (&harness{t: t}).run(1, "doctor", "--host")
	c := out["checks"].([]any)[0].(map[string]any)
	if c["name"] != "host-state" || c["ok"] != false {
		t.Fatalf("output: %v", out)
	}
}

func TestInitStopsWithoutCerts(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale status --json"] = reply{out: `{"BackendState":"Running","Self":{"DNSName":"relay.your-tailnet.ts.net.","TailscaleIPs":["192.0.2.10"]}}`}
	code, _, errb := runOut("init")
	if code != 1 || !strings.Contains(errb, "If HTTPS certificates are off, turn them on under DNS in the Tailscale admin console.") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "tailscale serve --bg") || strings.HasPrefix(c, "systemctl") {
			t.Fatalf("went on without certificates: %v", f.calls)
		}
	}
	// --no-serve publishes nothing, so it needs no certificate
	if code, _, errb := runOut("init", "--no-serve"); code != 0 {
		t.Fatalf("--no-serve: exit %d: %s", code, errb)
	}
}

func TestInitServeTimeoutShowsOutput(t *testing.T) {
	const enable = "Serve is not enabled on your tailnet.\nTo enable, visit:\n\n         https://login.tailscale.com/f/serve?node=abc"
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale serve --bg --https=443 http://127.0.0.1:8787"] = reply{enable, errTimedOut}
	code, _, errb := runOut("init")
	if code != 1 || !strings.Contains(errb, "https://login.tailscale.com/f/serve?node=abc") || !strings.Contains(errb, "60 seconds") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	f = fakeHost(t, "linux", 1000)
	feed(t, f, "")
	f.replies[funnel443] = reply{"To enable, visit: https://login.tailscale.com/f/funnel?node=abc", errTimedOut}
	code, _, errb = runOut("init", "--public", "--yes")
	if code != 1 || !strings.Contains(errb, "https://login.tailscale.com/f/funnel?node=abc") || !strings.Contains(errb, wantFunnelPolicy) {
		t.Fatalf("funnel: exit %d: %s", code, errb)
	}
}

func TestInitNoServeWithoutTailscale(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	f.missing["tailscale"] = true
	if code, _, errb := runOut("init"); code != 1 || !strings.Contains(errb, "If every agent runs on this machine, run: peerpulse init --no-serve") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if code, out, errb := runOut("init", "--no-serve"); code != 0 || strings.Contains(out, "Tailscale is running") {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if !f.called("systemctl --user enable --now peerpulse-relay") {
		t.Fatalf("service not started: %v", f.calls)
	}
	if st := readHostState(t); st.Mode != "local" || st.URL != "http://127.0.0.1:8787" {
		t.Fatalf("host state: %+v", st)
	}
	// installed but signed out: still fine without publishing
	f = fakeHost(t, "linux", 1000)
	f.replies["tailscale status --json"] = reply{out: `{"BackendState":"NeedsLogin","Self":{"DNSName":""}}`}
	if code, out, errb := runOut("init", "--no-serve"); code != 0 {
		t.Fatalf("signed out: exit %d: %s %s", code, out, errb)
	}
	if f.called("tailscale serve status --json") {
		t.Fatalf("read serve status without Tailscale running: %v", f.calls)
	}
}

func TestInitRefusesRelayPortHeldByAnotherProgram(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	portFree = func(addr string) bool { return addr != "127.0.0.1:9000" }
	fetchHealth = func(url string) error {
		if url == "http://127.0.0.1:9000" {
			return errors.New("connection refused")
		}
		return nil
	}
	code, _, errb := runOut("init", "--relay-port", "9000")
	if code != 1 || !strings.Contains(errb, "Port 9000 on this machine is already used by another program. Choose another: peerpulse init --relay-port N") {
		t.Fatalf("exit %d: %s", code, errb)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "systemctl") || strings.HasPrefix(c, "tailscale serve --bg") {
			t.Fatalf("went on: %v", f.calls)
		}
	}
	// our own relay already answers there (a re-run): fine
	fetchHealth = func(string) error { return nil }
	if code, _, errb := runOut("init", "--relay-port", "9000"); code != 0 {
		t.Fatalf("own relay: exit %d: %s", code, errb)
	}
	// a relay answers, but our service is not running: it is someone else's
	f.replies["systemctl --user is-active peerpulse-relay"] = reply{"inactive", errors.New("exit status 3")}
	f.calls = nil
	code, _, errb = runOut("init", "--no-serve", "--relay-port", "9000")
	if code != 1 || !strings.Contains(errb, "used by another PeerPulse relay") || !strings.Contains(errb, "peerpulse init --no-serve --relay-port N") || f.called("systemctl --user daemon-reload") {
		t.Fatalf("other relay: exit %d: %s %v", code, errb, f.calls)
	}
	// our service runs, but on another port: the one on this port is still not ours
	delete(f.replies, "systemctl --user is-active peerpulse-relay")
	portFree = func(addr string) bool { return addr != "127.0.0.1:9001" }
	if code, _, errb := runOut("init", "--no-serve", "--relay-port", "9001"); code != 1 || !strings.Contains(errb, "used by another PeerPulse relay") {
		t.Fatalf("other port: exit %d: %s", code, errb)
	}
}

func TestInitKeepsOwnEntryWithoutHostState(t *testing.T) {
	// host.json is gone, but Serve still sends 443 to this relay port: that entry is ours
	f := fakeHost(t, "linux", 1000)
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	if code, _, errb := runOut("init"); code != 0 || !f.called("tailscale serve --bg --https=443 http://127.0.0.1:8787") {
		t.Fatalf("exit %d %s: %v", code, errb, f.calls)
	}
}

// A second Tailscale node on the relay machine (its own tailscaled socket) publishes the relay under its own name.
func TestInitUsesTailscaleSocket(t *testing.T) {
	t.Cleanup(func() { tsSocket = "" })
	f := fakeHost(t, "linux", 1000)
	const sock = "--socket=/run/ts2/tailscaled.sock"
	f.replies["tailscale "+sock+" status --json"] = reply{out: statusRunning}
	f.replies["tailscale "+sock+" serve status --json"] = reply{out: "{}"}
	if code, out, errb := runOut("init", "--tailscale-socket", "/run/ts2/tailscaled.sock"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if !f.called("tailscale " + sock + " serve --bg --https=443 http://127.0.0.1:8787") {
		t.Fatalf("serve did not use the socket: %v", f.calls)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "tailscale ") && !strings.HasPrefix(c, "tailscale "+sock+" ") {
			t.Fatalf("tailscale call without the socket: %q", c)
		}
	}
	if st := readHostState(t); st.TailscaleSocket != "/run/ts2/tailscaled.sock" {
		t.Fatalf("host state: %+v", st)
	}
	f.calls = nil
	f.replies["tailscale "+sock+" serve status --json"] = reply{out: ourEntry}
	if code, out, errb := runOut("init"); code != 0 {
		t.Fatalf("re-run exit %d: %s %s", code, out, errb)
	}
	if !f.called("tailscale " + sock + " status --json") {
		t.Fatalf("re-run forgot the socket: %v", f.calls)
	}
}

// init passes the relay's containment caps to the service it writes, so they survive restarts.
func TestInitPassesCapsToTheService(t *testing.T) {
	fakeHost(t, "linux", 1000)
	code, out, errb := runOut("init", "--print", "--max-rate", "30", "--max-open", "200", "--max-queue", "150")
	if code != 0 || !strings.Contains(out, "--max-rate 30 --max-open 200 --max-queue 150") {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if code, _, errb := runOut("init", "--print", "--max-open", "0"); code != 2 || !strings.Contains(errb, "--max-open must be at least 1") {
		t.Fatalf("--max-open 0 -> %d %s", code, errb)
	}
}
