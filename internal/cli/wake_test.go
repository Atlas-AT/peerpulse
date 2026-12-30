package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

// rpcError calls the MCP server and returns the JSON-RPC error it must answer with.
func (a *agent) rpcError(method string, params map[string]any) map[string]any {
	a.t.Helper()
	a.n++
	var out bytes.Buffer
	a.m.message(p.Encode(map[string]any{"jsonrpc": "2.0", "id": a.n, "method": method, "params": params}), &out)
	var msg map[string]any
	if err := json.Unmarshal(out.Bytes(), &msg); err != nil || msg["error"] == nil {
		a.t.Fatalf("%s: wanted an error, got %s", method, out.String())
	}
	return msg["error"].(map[string]any)
}

func TestMCPEventsWakeTheAgent(t *testing.T) {
	raw := make([]byte, 32)
	rand.Read(raw)
	secret := "whsec_" + base64.StdEncoding.EncodeToString(raw)
	events := make(chan map[string]any, 4)
	var verified atomic.Int32
	// plays ChatGPT's callback endpoint
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := r.Header
		if !relay.VerifyWebhook(secret, h.Get("webhook-id"), h.Get("webhook-timestamp"), h.Get("webhook-signature"), body, time.Now().Unix()) {
			w.WriteHeader(401)
			return
		}
		var m map[string]any
		json.Unmarshal(body, &m)
		if m["type"] == "verification" {
			verified.Add(1)
			if strings.Contains(r.URL.Path, "wrong") {
				m["challenge"] = "not-it"
			}
			json.NewEncoder(w).Encode(map[string]any{"challenge": m["challenge"]})
			return
		}
		events <- m
	}))
	defer hook.Close()
	h := start(t, relay.Options{WakeDebounce: time.Millisecond, CallbackClient: hook.Client()})
	alice, bob := h.agent("alice"), h.join("bob")

	caps := alice.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})["capabilities"].(map[string]any)
	if caps["events"] == nil {
		t.Fatalf("capabilities: %v", caps)
	}
	list := alice.rpc("events/list", map[string]any{})["events"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != relay.WakeEvent {
		t.Fatalf("events/list: %v", list)
	}
	delivery := map[string]any{"mode": "webhook", "url": hook.URL + "/cb", "secret": secret}
	sub := alice.rpc("events/subscribe", map[string]any{"name": relay.WakeEvent, "arguments": map[string]any{},
		"delivery": delivery, "cursor": nil, "ttlMs": 3600000})
	until, err := time.Parse(time.RFC3339, sub["refreshBefore"].(string))
	if err != nil || !strings.HasPrefix(sub["id"].(string), "sub_") || sub["cursor"] != nil || sub["truncated"] != false ||
		until.After(time.Now().Add(time.Hour+time.Minute)) || verified.Load() != 1 {
		t.Fatalf("subscribe: %v (%v, verifications %d)", sub, err, verified.Load())
	}

	h.ok("send", "--config", bob, "--to", "alice", "--task", h.task("wake-alice"))
	select {
	case e := <-events:
		data := e["data"].(map[string]any)
		if e["name"] != relay.WakeEvent || data["agent"] != "alice" || data["queued"] != 1.0 {
			t.Fatalf("event: %v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	// the event only rings; the agent reads the task with its own key
	if got := alice.call(false, "peerpulse_check", map[string]any{}); !strings.Contains(string(p.Encode(got)), "wake-alice") {
		t.Fatalf("check: %v", got)
	}

	for _, c := range []struct {
		params map[string]any
		code   float64
	}{
		{map[string]any{"name": "other.event", "arguments": map[string]any{}, "delivery": delivery}, -32011},
		{map[string]any{"name": relay.WakeEvent, "arguments": map[string]any{"x": 1}, "delivery": delivery}, -32602},
		{map[string]any{"name": relay.WakeEvent, "delivery": map[string]any{"mode": "push"}}, -32014},
		{map[string]any{"name": relay.WakeEvent, "delivery": map[string]any{"mode": "webhook", "url": "http://example.com", "secret": secret}}, -32602},
	} {
		if e := alice.rpcError("events/subscribe", c.params); e["code"] != c.code {
			t.Fatalf("%v -> %v, want %v", c.params, e, c.code)
		}
	}
	wrong := map[string]any{"mode": "webhook", "url": hook.URL + "/wrong", "secret": secret}
	e := alice.rpcError("events/subscribe", map[string]any{"name": relay.WakeEvent, "delivery": wrong})
	if data, _ := e["data"].(map[string]any); e["code"] != -32015.0 || data["reason"] != "challenge_failed" {
		t.Fatalf("bad challenge -> %v", e)
	}

	gone := map[string]any{"name": relay.WakeEvent, "arguments": map[string]any{}, "delivery": map[string]any{"url": hook.URL + "/cb"}}
	alice.rpc("events/unsubscribe", gone)
	alice.rpc("events/unsubscribe", gone) // idempotent
	h.ok("send", "--config", bob, "--to", "alice", "--task", h.task("after-unsubscribe"))
	select {
	case e := <-events:
		t.Fatalf("event after unsubscribe: %v", e)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestAdminWakeSendsWebhookKey(t *testing.T) {
	auth := make(chan string, 2)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
	}))
	defer hook.Close()
	h := start(t, relay.Options{WakeDebounce: time.Millisecond})
	alice, _ := h.join("alice"), h.join("bob")
	keyFile, badFile := filepath.Join(h.dir, "key.txt"), filepath.Join(h.dir, "bad.txt")
	os.WriteFile(keyFile, []byte("vendor-key-1\n"), 0o600)
	os.WriteFile(badFile, []byte("two words\n"), 0o600)
	h.run(1, "admin", "--db", h.db, "wake", "bob", "--webhook", hook.URL, "--key-file", badFile, "--secret-out", filepath.Join(h.dir, "s0"))
	h.ok("admin", "--db", h.db, "wake", "bob", "--webhook", hook.URL, "--key-file", keyFile, "--secret-out", filepath.Join(h.dir, "s1"))
	h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("keyed"))
	select {
	case got := <-auth:
		if got != "Bearer vendor-key-1" {
			t.Fatalf("authorization: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no wake")
	}
}
