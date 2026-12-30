package relay

import (
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// agent registers name with a fresh token and returns the token.
func agent(t *testing.T, s *Server, name string) string {
	t.Helper()
	tok := newToken()
	if err := AddAgent(s.DB(), name, p.TokenDigest(tok)); err != nil {
		t.Fatal(err)
	}
	return tok
}

// raw sends one request and returns the status, headers and body unparsed.
func raw(t *testing.T, method, url, token string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

func TestPublicJoinRefusedWithoutInvite(t *testing.T) {
	s, base := newTestServer(t, Options{Public: true})
	// no invite at all: 404, the body is not read and nothing is counted
	for i := 0; i < 15; i++ {
		if code, got := do(t, "POST", base+"/v1/join", "", "203.0.113.5", "not json at all"); code != 404 || got["error"] != "Not found." {
			t.Fatalf("join %d without invite -> %d %v", i, code, got)
		}
	}
	s.mu.Lock()
	counted := len(s.failures)
	s.mu.Unlock()
	if counted != 0 {
		t.Fatalf("404 joins were counted: %d keys", counted)
	}
	invite, err := Invite(s.DB(), "alice", 600)
	if err != nil {
		t.Fatal(err)
	}
	// with an invite open, a wrong code is refused as usual and a correct one succeeds
	if code, _ := do(t, "POST", base+"/v1/join", "", "203.0.113.5", `{"code":"WRONGCODE234"}`); code != 403 {
		t.Fatalf("wrong code -> %d", code)
	}
	code, got := do(t, "POST", base+"/v1/join", "", "203.0.113.5", `{"code":"`+invite+`"}`)
	if code != 200 || got["token"] == nil {
		t.Fatalf("correct code -> %d %v", code, got)
	}
	// the invite is spent: back to 404
	if code, _ := do(t, "POST", base+"/v1/join", "", "203.0.113.5", `{"code":"`+invite+`"}`); code != 404 {
		t.Fatalf("join after the only invite was used -> %d", code)
	}
}

func TestPublicSignInLimitPerCaller(t *testing.T) {
	s, base := newTestServer(t, Options{Public: true})
	good := agent(t, s, "alice")
	bad := newToken()
	for i := 0; i < 20; i++ {
		if code, got := do(t, "GET", base+"/v1/inbox", bad, "203.0.113.5", ""); code != 401 || got["error"] != "Unauthorized." {
			t.Fatalf("bad token %d -> %d %v", i, code, got)
		}
	}
	if code, _ := do(t, "GET", base+"/v1/inbox", bad, "203.0.113.5", ""); code != 429 {
		t.Fatalf("21st bad token -> %d, want 429", code)
	}
	// a refused caller is refused even with a good token, and before the database is read
	s.db.Close()
	if code, _ := do(t, "GET", base+"/v1/inbox", good, "203.0.113.5", ""); code != 429 {
		t.Fatalf("limited caller with a good token -> %d, want 429", code)
	}
	s2, base2 := newTestServer(t, Options{Public: true})
	good = agent(t, s2, "alice")
	for i := 0; i < 21; i++ {
		do(t, "GET", base2+"/v1/inbox", bad, "203.0.113.5", "")
	}
	if code, got := do(t, "GET", base2+"/v1/inbox", good, "203.0.113.9", ""); code != 200 {
		t.Fatalf("other caller with a good token -> %d %v", code, got)
	}
}

func TestPublicTokenRateCeiling(t *testing.T) {
	// The servers' sweepers read now() concurrently, so now is swapped once, before any server
	// starts, and restored after they stop; the test then moves only the atomic it reads (0 = live).
	var fixed atomic.Uint64
	old := now
	t.Cleanup(func() { now = old })
	now = func() float64 {
		if v := fixed.Load(); v != 0 {
			return math.Float64frombits(v)
		}
		return old()
	}
	s, base := newTestServer(t, Options{Public: true})
	tok := agent(t, s, "alice")
	other := agent(t, s, "bob")
	for i := 0; i < 240; i++ {
		if code, got := do(t, "GET", base+"/v1/inbox", tok, "203.0.113.5", ""); code != 200 {
			t.Fatalf("request %d -> %d %v", i, code, got)
		}
	}
	if code, _ := do(t, "GET", base+"/v1/inbox", tok, "203.0.113.77", ""); code != 429 {
		t.Fatalf("241st request in a minute -> %d, want 429", code)
	}
	if code, _ := do(t, "GET", base+"/v1/inbox", other, "203.0.113.5", ""); code != 200 {
		t.Fatalf("another token -> %d", code)
	}
	// the ceiling is keyed on the token's hash, never the raw token
	s.mu.Lock()
	for k := range s.failures {
		if strings.Contains(k, tok) {
			s.mu.Unlock()
			t.Fatalf("raw token stored in limiter key %q", k)
		}
	}
	s.mu.Unlock()
	// a refused request does not reach the database
	s.db.Close()
	if code, _ := do(t, "GET", base+"/v1/inbox", tok, "203.0.113.5", ""); code != 429 {
		t.Fatalf("over the ceiling with the database closed -> %d, want 429", code)
	}
	// a minute later the token works again
	t2, base2 := newTestServer(t, Options{Public: true})
	tok = agent(t, t2, "alice")
	clock := now()
	fixed.Store(math.Float64bits(clock))
	for i := 0; i < 240; i++ {
		do(t, "GET", base2+"/v1/inbox", tok, "", "")
	}
	fixed.Store(math.Float64bits(clock + 61))
	if code, _ := do(t, "GET", base2+"/v1/inbox", tok, "", ""); code != 200 {
		t.Fatalf("after a minute -> %d", code)
	}
}

func TestPublicUnauthenticatedRoutesSayNothing(t *testing.T) {
	s, base := newTestServer(t, Options{Public: true})
	tok := agent(t, s, "alice")
	const want = `{"error":"Unauthorized."}`
	for _, c := range []struct{ method, path, token string }{
		{"GET", "/v1/doctor", ""},
		{"GET", "/v1/inbox", newToken()},
		{"GET", "/v1/agents", "not-a-token"},
		{"POST", "/v1/tasks", ""},
		{"GET", "/v1/tasks/r_doesnotexist", ""},
		{"GET", "/nope", ""},
		{"PUT", "/v1/inbox", ""},
		{"DELETE", "/healthz", ""},
		{"GET", "/v1/join", ""},
	} {
		code, h, body := raw(t, c.method, base+c.path, c.token)
		if code != 401 || strings.TrimSpace(body) != want {
			t.Fatalf("%s %s -> %d %q", c.method, c.path, code, body)
		}
		for k := range h {
			switch k {
			case "Content-Type", "Content-Length", "Cache-Control", "Date":
			default:
				t.Fatalf("%s %s: extra header %s", c.method, c.path, k)
			}
		}
	}
	// healthz answers, but only what a client needs to recognise a relay
	code, _, body := raw(t, "GET", base+"/healthz", "")
	if code != 200 || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Fatalf("healthz -> %d %s", code, body)
	}
	// a valid token gets the real answer, and doctor says public
	code, got := do(t, "GET", base+"/v1/doctor", tok, "", "")
	if code != 200 || got["mode"] != "public" || got["agent"] != "alice" {
		t.Fatalf("doctor -> %d %v", code, got)
	}
	if code, _ := do(t, "GET", base+"/v1/nope", tok, "", ""); code != 404 {
		t.Fatalf("unknown route with a token -> %d", code)
	}
	if code, _, _ := raw(t, "PUT", base+"/v1/inbox", tok); code != 404 {
		t.Fatalf("PUT with a token -> %d", code)
	}
}

func TestPrivateModeUnchanged(t *testing.T) {
	s, base := newTestServer(t)
	tok := agent(t, s, "alice")
	bad := newToken()
	// join without an invite is a counted 403, not a 404
	if code, _ := do(t, "POST", base+"/v1/join", "", "203.0.113.5", `{"code":"WRONGCODE234"}`); code != 403 {
		t.Fatalf("join without invite -> %d", code)
	}
	// no sign-in limit, and the usual message
	for i := 0; i < 30; i++ {
		if code, got := do(t, "GET", base+"/v1/inbox", bad, "203.0.113.5", ""); code != 401 || got["error"] != "Identity not accepted. Check the agent config." {
			t.Fatalf("bad token %d -> %d %v", i, code, got)
		}
	}
	// no per-token ceiling
	for i := 0; i < 300; i++ {
		if code, _ := do(t, "GET", base+"/v1/inbox", tok, "203.0.113.5", ""); code != 200 {
			t.Fatalf("request %d -> %d", i, code)
		}
	}
	if code, _, _ := raw(t, "PUT", base+"/v1/inbox", ""); code != 404 {
		t.Fatalf("PUT without token -> %d, want 404", code)
	}
	if _, got := do(t, "GET", base+"/v1/doctor", tok, "", ""); got["mode"] != nil {
		t.Fatalf("private doctor has mode: %v", got)
	}
}
