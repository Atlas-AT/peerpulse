package cli

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

const (
	wantConfirm = `This will make the relay reachable from the public internet at https://relay.your-tailnet.ts.net.
Anyone can reach its sign-in; only agents holding a token can read or send work.
Private mode (the default) is safer and is enough for agents on your tailnet.
Type "public" to continue:`
	wantFunnelPolicy = `Funnel is not allowed for this machine. Add this to your tailnet policy, then run init --public again:
  "nodeAttrs": [{"target": ["tag:relay"], "attr": ["funnel"]}]`
	funnel443  = "tailscale funnel --bg --https=443 http://127.0.0.1:8787"
	ourFunnel  = `{"TCP":{"443":{"HTTPS":true}},"Web":{"relay.your-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8787"}}}},"AllowFunnel":{"relay.your-tailnet.ts.net:443":true}}`
	otherFunnl = `{"TCP":{"443":{"HTTPS":true}},"Web":{"relay.your-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}},"AllowFunnel":{"relay.your-tailnet.ts.net:443":true}}`
)

// feed makes text the confirmation input; healthz fetches are recorded as calls so order can be checked.
func feed(t *testing.T, f *fakeRunner, text string) {
	t.Helper()
	old := stdin
	t.Cleanup(func() { stdin = old })
	stdin = strings.NewReader(text)
	fetchHealth = func(url string) error { f.calls = append(f.calls, "healthz "+url); return nil }
}

// index is where line was called, or -1.
func (f *fakeRunner) index(line string) int {
	for i, c := range f.calls {
		if c == line {
			return i
		}
	}
	return -1
}

func inOrder(t *testing.T, f *fakeRunner, lines ...string) {
	t.Helper()
	last := -1
	for _, l := range lines {
		i := f.index(l)
		if i <= last {
			t.Fatalf("%q missing or out of order in %v", l, f.calls)
		}
		last = i
	}
}

func userUnit() string { return home(".config", "systemd", "user", "peerpulse-relay.service") }

func TestInitPublicNeedsConfirm(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	feed(t, f, "yes\n")
	code, out, errb := runOut("init", "--public")
	if code != 1 || !strings.Contains(out, wantConfirm) {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	for _, c := range f.calls {
		if c != "tailscale status --json" {
			t.Fatalf("ran %q before confirming", c)
		}
	}
	if entries, _ := os.ReadDir(home()); len(entries) != 0 {
		t.Fatalf("wrote %v before confirming", entries)
	}
	f = fakeHost(t, "linux", 1000)
	feed(t, f, "public\n")
	if code, out, errb := runOut("init", "--public"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	// the relay runs hardened and answers locally before Funnel publishes it
	inOrder(t, f, "systemctl --user enable --now peerpulse-relay", "healthz http://127.0.0.1:8787", funnel443,
		"healthz https://relay.your-tailnet.ts.net")
	for _, c := range f.calls {
		if strings.Contains(c, "tailscale serve --bg") {
			t.Fatalf("also ran Serve: %v", f.calls)
		}
	}
	if body, _ := os.ReadFile(userUnit()); !strings.Contains(string(body), " --port 8787 --public\n") {
		t.Fatalf("unit:\n%s", body)
	}
	if st := readHostState(t); st.Mode != "public" || st.PublishedPort != 443 || st.URL != "https://relay.your-tailnet.ts.net" {
		t.Fatalf("host state: %+v", st)
	}
}

func TestInitPublicYesFlag(t *testing.T) {
	f := fakeHost(t, "darwin", 501)
	feed(t, f, "")
	stdin = iotestFail{t}
	if code, out, errb := runOut("init", "--public", "--yes"); code != 0 || strings.Contains(out, "Type \"public\"") {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	if !f.called(funnel443) {
		t.Fatalf("calls: %v", f.calls)
	}
	if body, _ := os.ReadFile(home("Library", "LaunchAgents", "io.peerpulse.relay.plist")); !strings.Contains(string(body), "<string>--public</string>") {
		t.Fatalf("plist:\n%s", body)
	}
	// --print shows the Funnel command without asking or running it
	f = fakeHost(t, "linux", 1000)
	feed(t, f, "")
	stdin = iotestFail{t}
	if code, out, errb := runOut("init", "--public", "--print"); code != 0 || !strings.Contains(out, "Would run: "+funnel443) ||
		!strings.Contains(out, "--public") || f.called(funnel443) {
		t.Fatalf("exit %d: %s %s %v", code, out, errb, f.calls)
	}
	// Funnel ports only; no --no-serve, no --private
	for _, args := range [][]string{{"--port", "9000"}, {"--no-serve"}, {"--private"}} {
		f = fakeHost(t, "linux", 1000)
		if code, _, errb := runOut(append([]string{"init", "--public", "--yes"}, args...)...); code != 2 || len(f.calls) != 0 {
			t.Fatalf("%v: exit %d %s %v", args, code, errb, f.calls)
		}
	}
	// 443 and 8443 held by other apps: Funnel's third port
	f = fakeHost(t, "linux", 1000)
	f.replies["tailscale serve status --json"] = reply{out: `{"TCP":{"443":{"HTTPS":true},"8443":{"HTTPS":true}}}`}
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 || !f.called("tailscale funnel --bg --https=10000 http://127.0.0.1:8787") {
		t.Fatalf("exit %d %s: %v", code, errb, f.calls)
	}
}

type iotestFail struct{ t *testing.T }

func (r iotestFail) Read([]byte) (int, error) {
	r.t.Error("read stdin")
	return 0, io.EOF
}

func TestInitPublicFunnelRefused(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	for _, out := range []string{"Funnel not available; \"funnel\" node attribute not set.", "error: funnel not allowed for this node"} {
		f.replies[funnel443] = reply{out, errors.New("exit status 1")}
		code, _, errb := runOut("init", "--public", "--yes")
		if code != 1 || !strings.Contains(errb, wantFunnelPolicy) || !strings.Contains(errb, out) {
			t.Fatalf("exit %d: %s", code, errb)
		}
		if st := readHostState(t); st.Mode != "private" {
			t.Fatalf("host state: %+v", st)
		}
	}
	// any other failure is reported as it is
	f.replies[funnel443] = reply{"boom", errors.New("exit status 1")}
	if code, _, errb := runOut("init", "--public", "--yes"); code != 1 || strings.Contains(errb, "nodeAttrs") || !strings.Contains(errb, "boom") {
		t.Fatalf("exit %d: %s", code, errb)
	}
}

func TestInitPrivateSwitchesBack(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	feed(t, f, "")
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["tailscale serve status --json"] = reply{out: ourFunnel}
	f.calls = nil
	if code, out, errb := runOut("init", "--private"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	inOrder(t, f, "tailscale funnel --https=443 off", "tailscale serve --bg --https=443 http://127.0.0.1:8787",
		"systemctl --user restart peerpulse-relay")
	if body, _ := os.ReadFile(userUnit()); strings.Contains(string(body), "--public") {
		t.Fatalf("unit still public:\n%s", body)
	}
	if st := readHostState(t); st.Mode != "private" || st.PublishedPort != 443 {
		t.Fatalf("host state: %+v", st)
	}
	// --no-serve on a public host also ends Funnel before the relay loses its limits
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	f.calls = nil
	if code, _, errb := runOut("init", "--no-serve"); code != 0 {
		t.Fatal(errb)
	}
	inOrder(t, f, "tailscale funnel --https=443 off", "systemctl --user restart peerpulse-relay")
	if st := readHostState(t); st.Mode != "local" {
		t.Fatalf("host state: %+v", st)
	}
	// a Funnel entry on that port that is not PeerPulse's own is left alone
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["tailscale serve status --json"] = reply{out: otherFunnl}
	f.calls = nil
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	for _, c := range f.calls {
		if strings.Contains(c, " off") || strings.Contains(c, "--https=443") {
			t.Fatalf("touched another app's entry: %v", f.calls)
		}
	}
}

func TestDoctorHostSaysPublic(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["systemctl --user is-active peerpulse-relay"] = reply{out: "active\n"}
	f.replies["tailscale serve status --json"] = reply{out: ourFunnel}
	code, out, errb := runOut("doctor", "--host")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errb)
	}
	publishLine := false
	for _, l := range strings.Split(out, "\n") {
		publishLine = publishLine || (strings.Contains(l, `"detail"`) && strings.Contains(l, "Funnel") &&
			strings.Contains(l, "reachable from the public internet"))
	}
	if !publishLine || !strings.Contains(out, `"mode": "public"`) {
		t.Fatalf("output:\n%s", out)
	}
	h := &harness{t: t}
	var names []string
	for _, c := range h.run(0, "doctor", "--host")["checks"].([]any) {
		names = append(names, c.(map[string]any)["name"].(string))
	}
	if got := strings.Join(names, ","); got != "host-state,service,hardened,publish,published-address" {
		t.Fatalf("checks: %s", got)
	}
	// Serve still sends the port to the relay but Funnel is off: the publish check fails and says --public
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	out2 := h.run(1, "doctor", "--host")
	last := out2["checks"].([]any)[len(out2["checks"].([]any))-1].(map[string]any)
	if last["name"] != "publish" || !strings.Contains(last["fix"].(string), "peerpulse init --public") {
		t.Fatalf("output: %v", out2)
	}
	// the relay on the port is not the hardened one
	f.replies["tailscale serve status --json"] = reply{out: ourFunnel}
	probePublic = func(string) error { return errNotPublic }
	out2 = h.run(1, "doctor", "--host")
	last = out2["checks"].([]any)[len(out2["checks"].([]any))-1].(map[string]any)
	if last["name"] != "hardened" || last["detail"] != "The relay on this machine is not running in public mode. "+
		"Another PeerPulse service may be using port 8787; run peerpulse doctor --host." {
		t.Fatalf("output: %v", out2)
	}
}

func TestInitPublicNeedsHardenedRelay(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	f.replies["tailscale serve status --json"] = reply{out: ourEntry}
	// healthz answers, but the relay on the port gives the private 401
	probePublic = func(string) error { return errNotPublic }
	code, _, errb := runOut("init", "--public", "--yes")
	want := "The relay on this machine is not running in public mode, so nothing was published. " +
		"Another PeerPulse service may be using port 8787; run peerpulse doctor --host."
	if code != 1 || !strings.Contains(errb, want) || f.called(funnel443) {
		t.Fatalf("exit %d: %s %v", code, errb, f.calls)
	}
	if st := readHostState(t); st.Mode != "private" {
		t.Fatalf("host state: %+v", st)
	}
}

func TestProbePublic(t *testing.T) {
	if err := probePublic(start(t, relay.Options{Public: true}).url); err != nil {
		t.Fatalf("public relay: %v", err)
	}
	if err := probePublic(start(t, relay.Options{}).url); !errors.Is(err, errNotPublic) {
		t.Fatalf("private relay: %v", err)
	}
}

func TestLeavingPublicReadsLiveFunnel(t *testing.T) {
	f := fakeHost(t, "linux", 1000)
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	path, _ := hostStatePath()
	f.replies["tailscale serve status --json"] = reply{out: ourFunnel}
	// host.json lost while Funnel is still on: Funnel still goes off before the relay loses its limits
	os.Remove(path)
	f.calls = nil
	if code, _, errb := runOut("init"); code != 0 {
		t.Fatal(errb)
	}
	inOrder(t, f, "tailscale funnel --https=443 off", "systemctl --user restart peerpulse-relay")
	// an unreadable host.json is an error, and nothing changes
	if code, _, errb := runOut("init", "--public", "--yes"); code != 0 {
		t.Fatal(errb)
	}
	os.WriteFile(path, []byte("{not json"), 0o600)
	f.calls = nil
	if code, _, errb := runOut("init"); code != 1 || !strings.Contains(errb, path) || f.called("tailscale funnel --https=443 off") ||
		f.called("systemctl --user restart peerpulse-relay") {
		t.Fatalf("exit %d: %s %v", code, errb, f.calls)
	}
	// Funnel off fails: stop, and the relay keeps its public limits
	os.Remove(path)
	f.replies["tailscale funnel --https=443 off"] = reply{"denied", errors.New("exit status 1")}
	f.calls = nil
	if code, _, errb := runOut("init"); code != 1 || f.called("systemctl --user restart peerpulse-relay") {
		t.Fatalf("exit %d: %s %v", code, errb, f.calls)
	}
	if body, _ := os.ReadFile(userUnit()); !strings.Contains(string(body), "--public") {
		t.Fatalf("unit lost --public:\n%s", body)
	}
}

func TestDoctorPassesAgainstPublicRelay(t *testing.T) {
	h := start(t, relay.Options{Public: true})
	cfg := h.join("alice")
	out := h.ok("doctor", "--config", cfg)
	if out["ok"] != true || out["mode"] != "public" {
		t.Fatalf("doctor: %v", out)
	}
}
