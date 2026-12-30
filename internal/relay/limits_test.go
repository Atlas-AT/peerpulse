package relay

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// newTestServer starts a relay on a free loopback port against a temp database.
func newTestServer(t *testing.T, opts ...Options) (*Server, string) {
	t.Helper()
	var o Options
	if len(opts) > 0 {
		o = opts[0]
	}
	s, err := Listen(filepath.Join(t.TempDir(), "relay.sqlite3"), 0, o)
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	return s, "http://127.0.0.1:" + strconv.Itoa(s.Port())
}

func do(t *testing.T, method, url, token, forwarded, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if forwarded != "" {
		req.Header.Set("X-Forwarded-For", forwarded)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	json.NewDecoder(resp.Body).Decode(&v)
	return resp.StatusCode, v
}

func TestJoinLimitIsPerCaller(t *testing.T) {
	s, base := newTestServer(t)
	bad := `{"code":"WRONGCODE234"}`
	for i := 0; i < 10; i++ {
		if code, _ := do(t, "POST", base+"/v1/join", "", "203.0.113.5", bad); code != 403 {
			t.Fatalf("bad join %d -> %d", i, code)
		}
	}
	if code, _ := do(t, "POST", base+"/v1/join", "", "203.0.113.5", bad); code != 429 {
		t.Fatalf("11th bad join from one caller -> %d, want 429", code)
	}
	invite, err := Invite(s.DB(), "alice", 600)
	if err != nil {
		t.Fatal(err)
	}
	code, got := do(t, "POST", base+"/v1/join", "", "203.0.113.9", `{"code":"`+invite+`"}`)
	if code != 200 || got["token"] == nil {
		t.Fatalf("other caller blocked: %d %v", code, got)
	}
}

func TestRemoveTellsCounterpart(t *testing.T) {
	s, base := newTestServer(t)
	tokens := map[string]string{"alice": newToken(), "bob": newToken()}
	for n, tok := range tokens {
		if err := AddAgent(s.DB(), n, p.TokenDigest(tok)); err != nil {
			t.Fatal(err)
		}
	}
	task := `{"to":"bob","task":{"task_id":"note-001","scope":"Say ok.","allowed":["Reply."],"not_allowed":["Nothing else."],"expected_files":[]},"files":[]}`
	if code, got := do(t, "POST", base+"/v1/tasks", tokens["alice"], "", task); code != 200 {
		t.Fatalf("send -> %d %v", code, got)
	}
	notified, err := Remove(s.DB(), "bob")
	if err != nil || len(notified) != 1 || notified[0] != "alice" {
		t.Fatalf("Remove -> %v, %v", notified, err)
	}
	code, got := do(t, "GET", base+"/v1/poll", tokens["alice"], "", "")
	replies, _ := got["replies"].([]any)
	if code != 200 || len(replies) != 1 {
		t.Fatalf("poll -> %d %v", code, got)
	}
	if r := replies[0].(map[string]any); r["reply_status"] != "cancelled" {
		t.Fatalf("reply = %v", r)
	}
}

func TestForgedForwardedForDoesNotDodgeLimit(t *testing.T) {
	_, base := newTestServer(t)
	bad := `{"code":"WRONGCODE234"}`
	for i := 0; i < 10; i++ {
		if code, _ := do(t, "POST", base+"/v1/join", "", "198.51.100."+strconv.Itoa(i+1)+", 203.0.113.5", bad); code != 403 {
			t.Fatalf("bad join %d -> %d", i, code)
		}
	}
	if code, _ := do(t, "POST", base+"/v1/join", "", "198.51.100.99, 203.0.113.5", bad); code != 429 {
		t.Fatalf("forged first entry dodged the limit: %d", code)
	}
}

func TestCallerKeyFallsBackToPeer(t *testing.T) {
	r, _ := http.NewRequest("POST", "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Add("X-Forwarded-For", "203.0.113.1")
	r.Header.Add("X-Forwarded-For", "x, not-an-ip")
	if got := callerKey(r); got != "127.0.0.1" {
		t.Fatalf("non-IP entry -> %q, want peer", got)
	}
	r.Header.Set("X-Forwarded-For", "9.9.9.9, 203.0.113.7")
	if got := callerKey(r); got != "203.0.113.7" {
		t.Fatalf("got %q, want last entry", got)
	}
	r.RemoteAddr = "192.0.2.4:1"
	if got := callerKey(r); got != "192.0.2.4" {
		t.Fatalf("non-loopback peer must ignore the header, got %q", got)
	}
}

func TestCallerKeyGroupsIPv6By64(t *testing.T) {
	r, _ := http.NewRequest("POST", "/", nil)
	key := func(remote, forwarded string) string {
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", forwarded)
		return callerKey(r)
	}
	a, b := key("[2001:db8:1:2::5]:1", ""), key("[2001:db8:1:2:ffff:1:2:3]:2", "")
	if a != "2001:db8:1:2::/64" || a != b {
		t.Fatalf("one /64 gave %q and %q", a, b)
	}
	if c := key("[2001:db8:1:3::5]:1", ""); c == a {
		t.Fatalf("another /64 shares the key %q", c)
	}
	if got := key("127.0.0.1:1", "2001:db8:1:2::9"); got != a {
		t.Fatalf("forwarded IPv6 -> %q", got)
	}
	if got := key("192.0.2.4:1", ""); got != "192.0.2.4" {
		t.Fatalf("IPv4 -> %q", got)
	}
}

func TestSweepPurgesOldFailures(t *testing.T) {
	s, _ := newTestServer(t)
	s.mu.Lock()
	s.failures["join|1.2.3.4"] = []time.Time{stamp().Add(-2 * time.Minute)}
	s.failures["join|5.6.7.8"] = []time.Time{stamp()}
	s.mu.Unlock()
	s.sweep()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.failures) != 1 || s.failures["join|5.6.7.8"] == nil {
		t.Fatalf("failures after sweep = %v", s.failures)
	}
}

// An invite that outlived its name's removal (Rekey racing admin remove) must not bring the name back.
func TestJoinRefusesRetiredName(t *testing.T) {
	s, base := newTestServer(t)
	db := s.DB()
	if _, err := db.Exec("INSERT INTO retired_names VALUES (?,?)", "ghost", now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO invites(code_sha256,name,expires_at) VALUES (?,?,?)", p.TokenDigest("GHOSTCODE234"), "ghost", now()+600); err != nil {
		t.Fatal(err)
	}
	if code, got := do(t, "POST", base+"/v1/join", "", "", `{"code":"GHOS-TCOD-E234"}`); code != 403 || got["token"] != nil {
		t.Fatalf("join -> %d %v", code, got)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM agents WHERE name='ghost'").Scan(&n)
	if n != 0 {
		t.Fatal("a retired name was joined")
	}
}
