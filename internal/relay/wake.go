package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// Agent-registered wakes follow the webhook mode of the draft MCP Events
// extension, as ChatGPT implements it: the agent's MCP server passes on the
// callback URL and signing secret its host supplied, the relay checks that
// the endpoint wants them, then POSTs a counts-only event there whenever the
// agent has new work. The relay stays the source of truth: an event only
// says that work may be waiting.

// WakeEvent is the one event the relay offers.
const WakeEvent = "peerpulse.wake"

const (
	maxSubs        = 4
	maxSubTTL      = 7 * 24 * 3600 // seconds
	subscribeLimit = 10            // subscribe and unsubscribe calls per agent per minute
)

// wakeConfig parses an agent's wake column, or returns nil when none is set.
func wakeConfig(wake sql.NullString) map[string]any {
	if !wake.Valid || wake.String == "" {
		return nil
	}
	v, err := p.ParseJSON([]byte(wake.String))
	m, _ := v.(map[string]any)
	if err != nil {
		return nil
	}
	return m
}

// liveSubs returns the subscriptions in cfg that have not expired at t.
func liveSubs(cfg map[string]any, t float64) []any {
	var out []any
	list, _ := cfg["subs"].([]any)
	for _, item := range list {
		sub, _ := item.(map[string]any)
		if exp, ok := p.IsInt(sub["expires"]); ok && float64(exp) > t {
			out = append(out, sub)
		}
	}
	return out
}

func subID(agent, hook string) string {
	sum := sha256.Sum256([]byte(agent + "\x00" + hook + "\x00" + WakeEvent))
	return "sub_" + hex.EncodeToString(sum[:12])
}

func validSecret(secret string) bool {
	raw, ok := strings.CutPrefix(secret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(raw)
	return ok && err == nil && len(key) >= 24 && len(key) <= 64
}

// casWake replaces an agent's wake only if it still holds old, so a change
// made meanwhile (by the owner or another call) is never overwritten.
func (s *Server) casWake(name string, old sql.NullString, next any) error {
	res, err := s.db.Exec("UPDATE agents SET wake=? WHERE name=? AND wake IS ?", next, name, old)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &httpError{status: 409, msg: "This agent's wake changed meanwhile. Try again.", reason: "conflict"}
	}
	return nil
}

func (s *Server) readWake(name string) (sql.NullString, map[string]any, error) {
	var wake sql.NullString
	err := s.db.QueryRow("SELECT wake FROM agents WHERE name=?", name).Scan(&wake)
	return wake, wakeConfig(wake), err
}

var ownerSet = &httpError{status: 409, msg: "The relay owner set a webhook for this agent. Ask them to clear it first.", reason: "owner"}

// allowWakeCall checks and counts one subscribe or unsubscribe call under a
// single lock, so parallel calls cannot all slip under the limit.
func (s *Server) allowWakeCall(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := "wake|" + name
	var recent []time.Time
	for _, t := range s.failures[k] {
		if stamp().Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= subscribeLimit {
		s.failures[k] = recent
		return false
	}
	s.failures[k] = append(recent, stamp())
	return true
}

func (s *Server) subscribe(name string, r *http.Request) (any, error) {
	if !s.allowWakeCall(name) { // every call counts, since each may send a request out
		return nil, fail(429, "Too many wake subscription calls. Wait a minute.")
	}
	d, err := s.body(r)
	if err != nil {
		return nil, err
	}
	hook, _ := d["url"].(string)
	secret, _ := d["secret"].(string)
	if !p.Keys(d, "url", "secret") && !p.Keys(d, "url", "secret", "ttl_seconds") {
		return nil, fail(400, "Expected url, secret and an optional ttl_seconds.")
	}
	if checkWebhookURL(hook) != nil || !strings.HasPrefix(hook, "https://") {
		return nil, fail(400, "The callback URL must be HTTPS, without credentials.")
	}
	if !validSecret(secret) {
		return nil, fail(400, "The secret must be whsec_ followed by base64 of 24 to 64 bytes.")
	}
	ttl := int64(maxSubTTL)
	if v := d["ttl_seconds"]; v != nil {
		n, ok := p.IsInt(v)
		if !ok || n < 1 {
			return nil, fail(400, "ttl_seconds must be a positive whole number.")
		}
		ttl = min(n, ttl)
	}
	id := subID(name, hook)
	wake, cfg, err := s.readWake(name)
	if err != nil {
		return nil, err
	}
	if cfg != nil && cfg["method"] != "mcp-events" {
		return nil, ownerSet
	}
	t := now()
	subs, known := []any{}, false
	for _, item := range liveSubs(cfg, t) {
		sub := item.(map[string]any)
		known = known || sub["url"] == hook
		if sub["id"] != id {
			subs = append(subs, sub)
		}
	}
	if len(subs) >= maxSubs {
		return nil, &httpError{status: 429, msg: "This agent already has 4 wake subscriptions. Remove one first.", reason: "subscriptions"}
	}
	// A URL this agent already verified is not challenged again.
	if !known {
		if reason := s.waker.verify(hook, secret, id); reason != "" {
			addEvent(s.db, nil, name, "wake_refused", map[string]any{"subscription": id, "reason": reason})
			return nil, &httpError{status: 422, msg: "The callback did not confirm the subscription.", reason: reason}
		}
	}
	expires := int64(t) + ttl
	subs = append(subs, map[string]any{"id": id, "url": hook, "secret": secret, "expires": expires})
	if err := s.casWake(name, wake, string(p.Encode(map[string]any{"method": "mcp-events", "subs": subs}))); err != nil {
		return nil, err
	}
	addEvent(s.db, nil, name, "wake_subscribed", map[string]any{"subscription": id})
	return map[string]any{"id": id, "refresh_before": time.Unix(expires, 0).UTC().Format(time.RFC3339)}, nil
}

func (s *Server) unsubscribe(name string, r *http.Request) (any, error) {
	if !s.allowWakeCall(name) {
		return nil, fail(429, "Too many wake subscription calls. Wait a minute.")
	}
	d, err := s.body(r)
	if err != nil {
		return nil, err
	}
	id, _ := d["id"].(string)
	if hook, ok := d["url"].(string); ok && p.Keys(d, "url") {
		id = subID(name, hook)
	} else if !p.Keys(d, "id") || id == "" {
		return nil, fail(400, "Expected url or id.")
	}
	wake, cfg, err := s.readWake(name)
	if err != nil {
		return nil, err
	}
	if cfg == nil || cfg["method"] != "mcp-events" {
		return map[string]any{"removed": false}, nil
	}
	subs, removed := []any{}, false
	for _, item := range liveSubs(cfg, now()) {
		if item.(map[string]any)["id"] == id {
			removed = true
		} else {
			subs = append(subs, item)
		}
	}
	if removed {
		var next any // the last one gone clears the wake
		if len(subs) > 0 {
			next = string(p.Encode(map[string]any{"method": "mcp-events", "subs": subs}))
		}
		if err := s.casWake(name, wake, next); err != nil {
			return nil, err
		}
		addEvent(s.db, nil, name, "wake_unsubscribed", map[string]any{"subscription": id})
	}
	return map[string]any{"removed": removed}, nil
}

// deliver makes one signed Standard Webhooks POST.
func deliver(client *http.Client, hook, secret, id string, ts int64, body []byte, extra map[string]string) (*http.Response, error) {
	sig, err := SignWebhook(secret, id, ts, body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", hook, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("webhook-signature", sig)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	return client.Do(req)
}

// verify sends a signed single-use challenge and returns "" when the endpoint
// echoes it, otherwise a failure category. Endpoint content is never returned.
func (w *waker) verify(hook, secret, sub string) string {
	challenge := newID()
	body := p.Encode(map[string]any{"type": "verification", "challenge": challenge})
	resp, err := deliver(w.callbacks, hook, secret, "msg_verification_"+newID(), time.Now().Unix(), body, map[string]string{"X-MCP-Subscription-Id": sub})
	if err != nil {
		var cert *tls.CertificateVerificationError
		var header tls.RecordHeaderError
		var alert tls.AlertError
		var ne net.Error
		switch {
		case errors.As(err, &ne) && ne.Timeout():
			return "timeout"
		case errors.As(err, &cert) || errors.As(err, &header) || errors.As(err, &alert):
			return "tls_error"
		}
		return "connection_refused"
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode/100 == 5:
		return "http_5xx"
	case resp.StatusCode/100 != 2:
		return "http_4xx"
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	v, _ := p.ParseJSON(raw)
	m, _ := v.(map[string]any)
	got, _ := m["challenge"].(string)
	if !hmac.Equal([]byte(got), []byte(challenge)) {
		return "challenge_failed"
	}
	return ""
}

var errNotPublic = errors.New("callback address is not public")

// Special-purpose blocks that IsPrivate and friends do not cover.
var nonPublic = func() (out []netip.Prefix) {
	for _, c := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

var globalV6 = netip.MustParsePrefix("2000::/3")

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, block := range nonPublic {
		if block.Contains(ip) {
			return false
		}
	}
	return ip.Is4() || globalV6.Contains(ip)
}

// publicClient reaches only public addresses, checked when each connection is
// made (so DNS cannot swap in a private one later), with no proxy and no
// redirects. TLS still checks the URL's own host name.
func publicClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errNotPublic
		}
		for _, ip := range ips {
			if !publicAddress(ip) {
				return nil, errNotPublic
			}
		}
		var errs []error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
	return &http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{Proxy: nil, DialContext: dial, TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: time.Minute}}
}
