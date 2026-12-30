package cli

import (
	"errors"

	p "github.com/atlas-at/peerpulse/internal/protocol"
	"github.com/atlas-at/peerpulse/internal/relay"
)

// MCP Events, webhook mode, as ChatGPT implements the draft extension: the
// host subscribes to peerpulse.wake and the relay rings its callback, with
// counts only, whenever this agent has new work. This server only passes the
// calls on with the agent's own key; the relay keeps each subscription,
// checks the callback and sends the events.
//
// Error codes follow the draft's numbering that OpenAI documents (-32011
// NotFound, -32012 Forbidden, -32013 ResourceExhausted, -32014 Unsupported,
// -32015 CallbackEndpointError). The draft moved them to -32023..-32027 on
// 2026-10-08; switch when ChatGPT does.

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

var wakeEventDef = map[string]any{
	"name": relay.WakeEvent,
	"description": "Work may be waiting for this PeerPulse agent: a task arrived, or a reply to a task it sent came back. " +
		"Carries counts only, never task text. Call peerpulse_check to see it.",
	"delivery":    []string{"webhook"},
	"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	"payloadSchema": map[string]any{"type": "object", "additionalProperties": false,
		"required": []string{"agent", "reason", "queued", "unseen_replies"},
		"properties": map[string]any{
			"agent":          str("This agent's PeerPulse name."),
			"reason":         str("task: work arrived for this agent. reply: a reply to its task came back."),
			"queued":         integer("Tasks waiting for this agent to claim."),
			"unseen_replies": integer("Replies this agent has not read yet."),
		}},
}

func (m *mcpServer) events(method string, params map[string]any) (any, *rpcError) {
	switch method {
	case "events/list":
		return map[string]any{"events": []any{wakeEventDef}}, nil
	case "events/subscribe":
		if text(params["name"]) != relay.WakeEvent {
			return nil, &rpcError{-32011, "Unknown event.", map[string]any{"kind": "event"}}
		}
		if args, ok := params["arguments"].(map[string]any); params["arguments"] != nil && (!ok || len(args) > 0) {
			return nil, &rpcError{-32602, "This event takes no arguments.", nil}
		}
		d, _ := params["delivery"].(map[string]any)
		if text(d["mode"]) != "webhook" {
			return nil, &rpcError{-32014, "Only webhook delivery is supported.", map[string]any{"feature": "delivery.mode"}}
		}
		payload := map[string]any{"url": text(d["url"]), "secret": text(d["secret"])}
		if ms, ok := p.IsInt(params["ttlMs"]); ok && ms > 0 {
			payload["ttl_seconds"] = min(ms, 7*24*3600*1000+999)/1000 + 1 // the relay grants at most 7 days
		}
		out, err := m.c.Object("/v1/wake/subscribe", payload, short)
		if err != nil {
			return nil, eventError(err)
		}
		// No replay: a cursor from the host cannot be honoured, so say delivery starts now.
		return map[string]any{"id": out["id"], "refreshBefore": out["refresh_before"], "cursor": nil,
			"truncated": params["cursor"] != nil}, nil
	}
	// events/unsubscribe
	payload := map[string]any{}
	if d, _ := params["delivery"].(map[string]any); text(d["url"]) != "" {
		payload["url"] = text(d["url"])
	} else if text(params["id"]) != "" {
		payload["id"] = text(params["id"])
	} else {
		return nil, &rpcError{-32602, "Give delivery.url.", nil}
	}
	if _, err := m.c.Object("/v1/wake/unsubscribe", payload, short); err != nil {
		return nil, eventError(err)
	}
	return map[string]any{}, nil // idempotent: one already gone is not an error
}

// eventError maps a relay refusal to the draft's error codes. -32015 is the
// code OpenAI documents for a callback that failed verification.
func eventError(err error) *rpcError {
	var re *relayError
	if !errors.As(err, &re) {
		return &rpcError{-32603, err.Error(), nil}
	}
	switch {
	case re.Status == 422:
		return &rpcError{-32015, err.Error(), map[string]any{"reason": re.Reason}}
	case re.Status == 400:
		return &rpcError{-32602, err.Error(), nil}
	case re.Status == 401 || (re.Status == 409 && re.Reason == "owner"):
		return &rpcError{-32012, err.Error(), nil}
	case re.Status == 429:
		limit := re.Reason
		if limit == "" {
			limit = "rate"
		}
		return &rpcError{-32013, err.Error(), map[string]any{"limit": limit}}
	}
	return &rpcError{-32603, err.Error(), nil}
}
