package cli

import (
	"encoding/json"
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

const (
	wantLocal   = "Nothing answered on that port on this computer: the relay is not running here. Run peerpulse doctor --host."
	wantConnect = "The relay's name was found but nothing answered on that port. Check that the relay machine is awake and that your tailnet policy lets this machine reach it."
	wantTLS     = "Something answered but could not prove it is the relay. Another program may be using that port on the relay machine, or HTTPS certificates are off for the tailnet. Run peerpulse doctor --host on the relay machine."
	wantHealth  = "A web server answered but it is not a PeerPulse relay. Check the address and port."
	wantSignIn  = "The relay is reachable but did not accept this agent's token. Ask the owner for a new code: peerpulse add NAME."
	wantSlow    = "The relay machine accepted the connection but did not answer in time. Try again in a minute; if it keeps happening, run peerpulse doctor --host on the relay machine."
	wantGateway = "The relay machine answered but the relay program is not running. Run peerpulse doctor --host on the relay machine."
)

// doctorAt runs doctor against a config whose URL is replaced (and token optionally replaced).
func doctorAt(t *testing.T, h *harness, url, token string, want int, stop ...bool) (map[string]any, []map[string]any) {
	t.Helper()
	cfg := h.join("alice")
	if len(stop) > 0 {
		h.srv.Close()
	}
	raw, _ := os.ReadFile(cfg)
	var m map[string]string
	json.Unmarshal(raw, &m)
	if url != "" {
		m["url"] = url
	}
	if token != "" {
		m["token"] = token
	}
	cfg = filepath.Join(h.dir, "edited.json")
	b, _ := json.Marshal(m)
	os.WriteFile(cfg, b, 0o600)
	out := h.run(want, "doctor", "--config", cfg)
	var checks []map[string]any
	for _, c := range out["checks"].([]any) {
		checks = append(checks, c.(map[string]any))
	}
	return out, checks
}

func lastCheck(t *testing.T, checks []map[string]any, name, fix string) {
	t.Helper()
	c := checks[len(checks)-1]
	if c["name"] != name || c["ok"] != false || c["fix"] != fix {
		t.Fatalf("want last check %q failing with fix %q, got %v", name, fix, c)
	}
}

func TestDoctorAllGood(t *testing.T) {
	h := start(t, relay.Options{})
	out, checks := doctorAt(t, h, "", "", 0)
	if out["identity_source"] != "flag" {
		t.Fatalf("source: %v", out["identity_source"])
	}
	t.Setenv("PEERPULSE_CONFIG", filepath.Join(h.dir, "edited.json")) // no --config: the per-user file route
	out = h.ok("doctor")
	var names []string
	for _, c := range checks {
		if c["ok"] != true {
			t.Fatalf("check failed: %v", c)
		}
		names = append(names, c["name"].(string))
	}
	if got := strings.Join(names, ","); got != "identity,address,resolve,connect,health,sign-in,outbox" {
		t.Fatalf("checks: %s", got)
	}
	if out["ok"] != true || out["identity_source"] != "file" || out["agent"] != "alice" || out["protocol"] == nil {
		t.Fatalf("output: %v", out)
	}
}

func TestDoctorStopsAtConnect(t *testing.T) {
	h := start(t, relay.Options{})
	out, checks := doctorAt(t, h, "", "", 1, true)
	if out["ok"] != false {
		t.Fatalf("ok: %v", out["ok"])
	}
	lastCheck(t, checks, "connect", wantLocal) // the test relay is on loopback; no tailnet advice
	if len(checks) != 4 {
		t.Fatalf("did not stop at the first failure: %v", checks)
	}
}

func TestDoctorNotARelay(t *testing.T) {
	h := start(t, relay.Options{})
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hi")) }))
	defer web.Close()
	_, checks := doctorAt(t, h, web.URL, "", 1)
	lastCheck(t, checks, "health", wantHealth)
}

func TestDoctorGatewayAnswersForDeadRelay(t *testing.T) {
	h := start(t, relay.Options{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }))
	defer gw.Close()
	_, checks := doctorAt(t, h, gw.URL, "", 1)
	lastCheck(t, checks, "health", wantGateway)
}

func TestDoctorBadToken(t *testing.T) {
	h := start(t, relay.Options{})
	_, checks := doctorAt(t, h, "", strings.Repeat("a", 43), 1)
	lastCheck(t, checks, "sign-in", wantSignIn)
}

func TestDoctorNeverPrintsToken(t *testing.T) {
	h := start(t, relay.Options{})
	cfg := h.join("alice")
	raw, _ := os.ReadFile(cfg)
	var m map[string]string
	json.Unmarshal(raw, &m)
	for _, want := range []int{0, 1} {
		if want == 1 {
			h.srv.Close()
		}
		code, out, errb := runOut("doctor", "--config", cfg)
		if code != want || strings.Contains(out+errb, m["token"]) {
			t.Fatalf("exit %d, token leaked or wrong exit: %s %s", code, out, errb)
		}
	}
}

func TestDoctorTLSMismatch(t *testing.T) {
	h := start(t, relay.Options{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	_, checks := doctorAt(t, h, srv.URL, "", 1)
	lastCheck(t, checks, "tls", wantTLS)
}

func TestDoctorWarnsAboutOpenIdentityFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix modes")
	}
	h := start(t, relay.Options{})
	joined, err := os.ReadFile(h.join("alice"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "my agent.json") // the space must survive a paste into a shell
	if err := os.WriteFile(cfg, joined, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode os.FileMode
		warn bool
	}{{0o600, false}, {0o400, false}, {0o644, true}, {0o640, true}, {0o602, true}} {
		if err := os.Chmod(cfg, tc.mode); err != nil {
			t.Fatal(err)
		}
		out := h.ok("doctor", "--config", cfg) // a warning never fails the run
		c := out["checks"].([]any)[0].(map[string]any)
		detail, _ := c["detail"].(string)
		fix, _ := c["fix"].(string)
		if c["name"] != "identity" || c["ok"] != true || strings.Contains(detail, "warning") != tc.warn {
			t.Errorf("mode %o: %v", tc.mode, c)
		}
		if want := "Make it private: chmod 600 '" + cfg + "'"; tc.warn && fix != want || !tc.warn && fix != "" {
			t.Errorf("mode %o: fix %q", tc.mode, fix)
		}
	}
}

func TestDoctorNoIdentity(t *testing.T) {
	h := &harness{t: t}
	out := h.run(1, "doctor", "--config", filepath.Join(t.TempDir(), "missing.json"))
	c := out["checks"].([]any)[0].(map[string]any)
	if out["ok"] != false || c["name"] != "identity" || c["ok"] != false || !strings.Contains(c["detail"].(string), "No agent config") {
		t.Fatalf("output: %v", out)
	}
}

func TestDoctorReportsQueuedOutbox(t *testing.T) {
	h := start(t, relay.Options{})
	cfg := h.join("alice")
	id, _ := resolveIdentity(&parsed{opts: map[string][]string{"config": {cfg}}})
	if err := enqueue(id, "/v1/tasks", map[string]any{"x": 1}); err != nil {
		t.Fatal(err)
	}
	checks := h.ok("doctor", "--config", cfg)["checks"].([]any)
	last := checks[len(checks)-1].(map[string]any)
	if last["name"] != "outbox" || last["ok"] != true || !strings.HasPrefix(last["detail"].(string), "1 queued") {
		t.Fatalf("outbox check: %v", last)
	}
}

func TestDoctorHangingRelayIsNotGateway(t *testing.T) {
	h := start(t, relay.Options{})
	defer func(d time.Duration) { healthTimeout = d }(healthTimeout)
	healthTimeout = 200 * time.Millisecond
	done := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-done }))
	defer hang.Close()
	defer close(done)
	_, checks := doctorAt(t, h, hang.URL, "", 1)
	lastCheck(t, checks, "health", wantSlow)
}
