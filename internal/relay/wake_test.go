package relay

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func whsec() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "whsec_" + base64.StdEncoding.EncodeToString(b)
}

// receiver plays ChatGPT's callback endpoint: it checks every signature,
// answers the verification challenge (wrongly on a path containing "wrong") and collects events.
type receiver struct {
	srv      *httptest.Server
	secret   string
	events   chan map[string]any
	headers  chan http.Header
	verified atomic.Int32
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{secret: whsec(), events: make(chan map[string]any, 8), headers: make(chan http.Header, 8)}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		h := req.Header
		if !VerifyWebhook(r.secret, h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature"), body, time.Now().Unix()) {
			w.WriteHeader(401)
			return
		}
		var m map[string]any
		json.Unmarshal(body, &m)
		if m["type"] == "verification" {
			r.verified.Add(1)
			c := m["challenge"]
			if strings.Contains(req.URL.Path, "wrong") {
				c = "not-it"
			}
			json.NewEncoder(w).Encode(map[string]any{"challenge": c})
			return
		}
		r.headers <- h.Clone()
		r.events <- m
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func subscribe(t *testing.T, base, token, url, secret string, extra ...any) (int, map[string]any) {
	t.Helper()
	body := map[string]any{"url": url, "secret": secret}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i].(string)] = extra[i+1]
	}
	return post(t, base, token, "/v1/wake/subscribe", body)
}

func noEvent(t *testing.T, r *receiver) {
	t.Helper()
	select {
	case e := <-r.events:
		t.Fatalf("unexpected event: %v", e)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestWakeSendsVendorKey(t *testing.T) {
	type hit struct {
		h    http.Header
		body []byte
	}
	hits := make(chan hit, 2)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- hit{r.Header.Clone(), body}
	}))
	defer hook.Close()
	s, base := newTestServer(t, Options{WakeDebounce: time.Millisecond})
	alice := agent(t, s, "alice")
	agent(t, s, "bob")
	if _, err := SetWake(s.DB(), "bob", hook.URL, "bad key"); err == nil {
		t.Fatal("a key with a space was accepted")
	}
	secret, err := SetWake(s.DB(), "bob", hook.URL, "hook-key-123")
	if err != nil {
		t.Fatal(err)
	}
	if code, v := post(t, base, alice, "/v1/tasks", plain("bob", "k1")); code != 200 {
		t.Fatal(code, v)
	}
	select {
	case got := <-hits:
		if got.h.Get("Authorization") != "Bearer hook-key-123" {
			t.Fatalf("authorization: %q", got.h.Get("Authorization"))
		}
		if !VerifyWebhook(secret, got.h.Get("webhook-id"), got.h.Get("webhook-timestamp"), got.h.Get("webhook-signature"), got.body, time.Now().Unix()) {
			t.Fatal("signature did not verify")
		}
		if !strings.Contains(string(got.body), `"queued":1`) {
			t.Fatalf("body: %s", got.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no wake")
	}
	if list, _ := Agents(s.DB()); list[1].Name != "bob" || list[1].Wake != "webhook" {
		t.Fatalf("roster: %+v", list)
	}
}

func TestSubscribeVerifiesThenDelivers(t *testing.T) {
	r := newReceiver(t)
	s, base := newTestServer(t, Options{WakeDebounce: time.Millisecond, CallbackClient: r.srv.Client()})
	alice, bob := agent(t, s, "alice"), agent(t, s, "bob")
	code, v := subscribe(t, base, bob, r.srv.URL+"/cb", r.secret)
	id, _ := v["id"].(string)
	if code != 200 || !strings.HasPrefix(id, "sub_") || r.verified.Load() != 1 {
		t.Fatalf("subscribe -> %d %v (verifications %d)", code, v, r.verified.Load())
	}
	until, err := time.Parse(time.RFC3339, v["refresh_before"].(string))
	if err != nil || until.Before(time.Now().Add(6*24*time.Hour)) || until.After(time.Now().Add(7*24*time.Hour+time.Minute)) {
		t.Fatalf("refresh_before %v (%v)", v["refresh_before"], err)
	}
	// a refresh keeps the id and is not challenged again
	if code, again := subscribe(t, base, bob, r.srv.URL+"/cb", r.secret, "ttl_seconds", 120); code != 200 || again["id"] != id || r.verified.Load() != 1 {
		t.Fatalf("refresh -> %d %v (verifications %d)", code, again, r.verified.Load())
	}
	if code, v := post(t, base, alice, "/v1/tasks", plain("bob", "ev1")); code != 200 {
		t.Fatal(code, v)
	}
	select {
	case e := <-r.events:
		h := <-r.headers
		data, _ := e["data"].(map[string]any)
		if e["name"] != WakeEvent || e["eventId"] != h.Get("webhook-id") || h.Get("X-MCP-Subscription-Id") != id ||
			data["queued"] != 1.0 || data["agent"] != "bob" || data["reason"] != "task" || e["cursor"] != nil {
			t.Fatalf("event %v headers %v", e, h)
		}
		if _, err := time.Parse(time.RFC3339, e["timestamp"].(string)); err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(e); strings.Contains(string(raw), "ev1") {
			t.Fatalf("task text leaked: %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	if list, _ := Agents(s.DB()); list[1].Wake != "mcp-events" {
		t.Fatalf("roster: %+v", list)
	}
	// unsubscribe by url, then by id finds nothing; the wake is cleared
	if code, v := post(t, base, bob, "/v1/wake/unsubscribe", map[string]any{"url": r.srv.URL + "/cb"}); code != 200 || v["removed"] != true {
		t.Fatal(code, v)
	}
	if code, v := post(t, base, bob, "/v1/wake/unsubscribe", map[string]any{"id": id}); code != 200 || v["removed"] != false {
		t.Fatal(code, v)
	}
	post(t, base, alice, "/v1/tasks", plain("bob", "ev2"))
	noEvent(t, r)
}

func TestSubscribeRefusals(t *testing.T) {
	good := newReceiver(t)
	s, base := newTestServer(t, Options{WakeDebounce: time.Millisecond, CallbackClient: good.srv.Client()})
	alice, bob, kitt := agent(t, s, "alice"), agent(t, s, "bob"), agent(t, s, "kitt")
	expect := func(code int, v map[string]any, want int, reason string) {
		t.Helper()
		if code != want || (reason != "" && v["reason"] != reason) {
			t.Fatalf("-> %d %v, want %d %q", code, v, want, reason)
		}
	}
	code, v := subscribe(t, base, bob, "http://example.com/cb", good.secret)
	expect(code, v, 400, "")
	code, v = subscribe(t, base, bob, good.srv.URL, "whsec_"+base64.StdEncoding.EncodeToString([]byte("too short")))
	expect(code, v, 400, "")
	code, v = subscribe(t, base, bob, good.srv.URL+"/wrong", good.secret)
	expect(code, v, 422, "challenge_failed")
	post(t, base, alice, "/v1/tasks", plain("bob", "x1"))
	noEvent(t, good)
	// the owner's webhook stays in charge
	if _, err := SetWake(s.DB(), "kitt", "https://example.com/hook", ""); err != nil {
		t.Fatal(err)
	}
	code, v = subscribe(t, base, kitt, good.srv.URL, good.secret)
	expect(code, v, 409, "")
	// four subscriptions at most
	for i := 0; i < 4; i++ {
		code, v = subscribe(t, base, bob, good.srv.URL+"/"+string(rune('a'+i)), good.secret)
		expect(code, v, 200, "")
	}
	code, v = subscribe(t, base, bob, good.srv.URL+"/e", good.secret)
	expect(code, v, 429, "")
	// ten subscribe calls a minute per agent, counted before anything else
	for i := 0; i < 10; i++ {
		subscribe(t, base, alice, "http://example.com", good.secret)
	}
	code, v = subscribe(t, base, alice, good.srv.URL, good.secret)
	expect(code, v, 429, "")
	// parallel calls cannot all slip under the limit
	jarvis := agent(t, s, "jarvis")
	var passed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _ := subscribe(t, base, jarvis, "http://example.com", good.secret); code != 429 {
				passed.Add(1)
			}
		}()
	}
	wg.Wait()
	if passed.Load() != subscribeLimit {
		t.Fatalf("%d parallel calls passed the limit of %d", passed.Load(), subscribeLimit)
	}
}

func TestSubscriptionExpires(t *testing.T) {
	clock := movableClock(t)
	r := newReceiver(t)
	s, base := newTestServer(t, Options{WakeDebounce: time.Millisecond, CallbackClient: r.srv.Client()})
	alice, bob := agent(t, s, "alice"), agent(t, s, "bob")
	if code, v := subscribe(t, base, bob, r.srv.URL, r.secret, "ttl_seconds", 60); code != 200 {
		t.Fatal(code, v)
	}
	clock.Store(math.Float64bits(float64(time.Now().Unix() + 120)))
	post(t, base, alice, "/v1/tasks", plain("bob", "late"))
	noEvent(t, r)
}

func TestCallbacksReachOnlyPublicAddresses(t *testing.T) {
	r := newReceiver(t)
	s, base := newTestServer(t) // the real client: loopback is refused at connect time
	bob := agent(t, s, "bob")
	if code, v := subscribe(t, base, bob, r.srv.URL, r.secret); code != 422 || v["reason"] != "connection_refused" || r.verified.Load() != 0 {
		t.Fatalf("-> %d %v (verifications %d)", code, v, r.verified.Load())
	}
	for addr, want := range map[string]bool{"8.8.8.8": true, "2606:4700::1111": true, "127.0.0.1": false, "10.1.2.3": false,
		"100.100.100.100": false, "192.168.1.1": false, "169.254.169.254": false, "::1": false, "fd7a:115c:a1e0::1": false,
		"::ffff:10.0.0.1": false, "0.0.0.0": false, "198.18.0.1": false} {
		if got := publicAddress(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddress(%s) = %v", addr, got)
		}
	}
}
