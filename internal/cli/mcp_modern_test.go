package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

func modern(params map[string]any, version string, caps any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": version}
	if caps != nil {
		meta["io.modelcontextprotocol/clientCapabilities"] = caps
	}
	params["_meta"] = meta
	return params
}

// ChatGPT probes with server/discover; answering it lets each request carry
// its own version, so OpenAI's tunnel needs no initialize handshake first.
func TestMCPModernRequests(t *testing.T) {
	hook := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		json.NewEncoder(w).Encode(map[string]any{"challenge": m["challenge"]})
	}))
	defer hook.Close()
	h := start(t, relay.Options{CallbackClient: hook.Client()})
	alice := h.agent("alice")
	caps := map[string]any{}

	d := alice.rpc("server/discover", modern(nil, modernVersion, caps))
	c := d["capabilities"].(map[string]any)
	if d["resultType"] != "complete" || d["supportedVersions"].([]any)[0] != modernVersion || c["events"] == nil || c["tools"] == nil ||
		d["ttlMs"] != 0.0 || d["cacheScope"] != "private" || d["instructions"] == "" ||
		d["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"] == nil {
		t.Fatalf("discover: %v", d)
	}
	l := alice.rpc("tools/list", modern(nil, modernVersion, caps))
	if l["resultType"] != "complete" || l["ttlMs"] != 0.0 || len(l["tools"].([]any)) == 0 {
		t.Fatalf("tools/list: %v", l)
	}
	call := alice.rpc("tools/call", modern(map[string]any{"name": "peerpulse_check", "arguments": map[string]any{}}, modernVersion, caps))
	if call["resultType"] != "complete" || call["isError"] != false {
		t.Fatalf("tools/call: %v", call)
	}
	sub := alice.rpc("events/subscribe", modern(map[string]any{"name": relay.WakeEvent, "arguments": map[string]any{},
		"delivery": map[string]any{"mode": "webhook", "url": hook.URL, "secret": "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3"}}, modernVersion, caps))
	if sub["resultType"] != "complete" || sub["id"] == nil {
		t.Fatalf("subscribe: %v", sub)
	}
	if u := alice.rpc("events/unsubscribe", modern(map[string]any{"name": relay.WakeEvent, "arguments": map[string]any{},
		"delivery": map[string]any{"mode": "webhook", "url": hook.URL}}, modernVersion, caps)); u["resultType"] != "complete" {
		t.Fatalf("unsubscribe: %v", u)
	}

	if e := alice.rpcError("server/discover", modern(nil, modernVersion, nil)); e["code"] != -32602.0 {
		t.Fatalf("no capabilities: %v", e)
	}
	e := alice.rpcError("server/discover", modern(nil, "2027-01-01", caps))
	if data := e["data"].(map[string]any); e["code"] != -32022.0 || data["requested"] != "2027-01-01" {
		t.Fatalf("future version: %v", e)
	}
	if e := alice.rpcError("ping", modern(nil, modernVersion, caps)); e["code"] != -32601.0 {
		t.Fatalf("modern ping: %v", e)
	}
	if e := alice.rpcError("tools/list", map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion": 1, "io.modelcontextprotocol/clientCapabilities": caps}}); e["code"] != -32602.0 {
		t.Fatalf("number version: %v", e)
	}
	// notifications get no reply in either era
	var out bytes.Buffer
	alice.m.serve(strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}
{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}
{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}
`), &out)
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 1 || !strings.Contains(lines[0], `"id":9`) {
		t.Fatalf("serve: %q", out.String())
	}
	// legacy callers on the same process see exactly what they saw before,
	// including Claude Code's progressToken and a _meta that is not an object
	for _, params := range []map[string]any{
		{"name": "peerpulse_check", "arguments": map[string]any{}, "_meta": map[string]any{"progressToken": 1}},
		{"name": "peerpulse_check", "arguments": map[string]any{}, "_meta": "x"},
	} {
		got := alice.rpc("tools/call", params)
		want, _ := alice.m.handleLegacy("tools/call", params)
		var w map[string]any
		json.Unmarshal(p.Encode(want), &w)
		if !reflect.DeepEqual(got, w) {
			t.Fatalf("legacy tools/call changed: %v != %v", got, w)
		}
	}
	if e := alice.rpcError("server/discover", map[string]any{}); e["code"] != -32601.0 {
		t.Fatalf("legacy discover: %v", e)
	}
	alice.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if l := alice.rpc("tools/list", map[string]any{}); l["resultType"] != nil || l["ttlMs"] != nil || l["_meta"] != nil {
		t.Fatalf("legacy tools/list changed: %v", l)
	}
}
