package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

type config struct{ URL, Token string }

func fail(msg string) error { return &p.Error{Msg: msg} }

func loadConfig(path string) (*config, error) {
	data, err := p.LoadJSON(path, p.MaxTask)
	if err != nil {
		return nil, err
	}
	m, _ := data.(map[string]any)
	url, _ := m["url"].(string)
	token, _ := m["token"].(string)
	if !p.Keys(m, "url", "token") || url == "" || !p.Token.MatchString(token) {
		return nil, fail("Invalid agent configuration.")
	}
	return &config{url, token}, nil
}

// Client talks to one relay as one agent.
type Client struct {
	URL, Token string
	resolve    func() (*identity, error) // when set, the identity is resolved on each call
	notice     io.Writer                 // when set, the outbox is flushed before each call, notices go here
	queue      bool                      // state-changing calls that cannot reach the relay go to the outbox
}

var (
	errUnreachable = &p.Error{Msg: "Relay unreachable."}
	errNoRoute     = fmt.Errorf("%w Check the configured origin and private network. "+
		"If sending, check status or retry the same task ID and exact bytes.", errUnreachable)
)

// Call makes one relay request, after delivering anything waiting in the outbox.
// A state-changing call that cannot reach the relay is saved and returns exitQueued.
func (c *Client) Call(endpoint string, payload any, timeout time.Duration) (any, error) {
	id := &identity{URL: c.URL, Token: c.Token}
	if c.resolve != nil {
		var err error
		if id, err = c.resolve(); err != nil {
			return nil, err
		}
	}
	if c.notice != nil {
		// Older work could not be delivered: trying again now would only wait a second time and jump the queue.
		if _, left := flush(id, c, c.notice); left > 0 {
			if c.queue && queueable(endpoint, payload) && enqueue(id, endpoint, payload) == nil {
				return nil, exitQueued
			}
			return nil, errNoRoute
		}
	}
	v, err := c.send(id, endpoint, payload, timeout)
	if c.queue && errors.Is(err, errUnreachable) && queueable(endpoint, payload) {
		if enqueue(id, endpoint, payload) == nil {
			return nil, exitQueued
		}
	}
	return v, err
}

// send makes one relay request. Proxies are ignored on purpose: the relay is
// reached over a private route. Redirects are never followed.
func (c *Client) send(id *identity, endpoint string, payload any, timeout time.Duration) (any, error) {
	url, token := id.URL, id.Token
	origin, err := p.CheckURL(url)
	if err != nil {
		return nil, err
	}
	method, body := "GET", io.Reader(nil)
	if payload != nil {
		method, body = "POST", bytes.NewReader(p.Encode(payload))
	}
	req, err := http.NewRequest(method, origin+endpoint, body)
	if err != nil {
		return nil, fail("Invalid relay URL.")
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: dialRelay}
	client := &http.Client{Timeout: timeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errNoRoute
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 502, 503, 504: // a gateway (such as Tailscale Serve) in front of a stopped relay
		return nil, &gatewayError{resp.StatusCode}
	}
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail, reason := "", ""
		if info, err := p.ParseJSON(raw); err == nil {
			if m, ok := info.(map[string]any); ok {
				reason, _ = m["reason"].(string)
				if msg, _ := m["error"].(string); msg != "" {
					if len(msg) > 180 {
						msg = msg[:180]
					}
					detail = " " + string(p.Encode(msg))
				}
			}
		}
		return nil, &relayError{resp.StatusCode, detail, reason}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, p.MaxBody+1))
	if err != nil {
		return nil, fail("Relay response was cut short.")
	}
	if len(raw) > p.MaxBody {
		return nil, fail("Relay response exceeded its size limit.")
	}
	return p.ParseJSON(raw)
}

// gatewayError is a 502/503/504; it still counts as errUnreachable, so the outbox treats it as one.
type gatewayError struct{ status int }

func (e *gatewayError) Error() string {
	return fmt.Sprintf("%s The gateway answered HTTP %d; the relay behind it is not running.", errUnreachable.Msg, e.status)
}
func (e *gatewayError) Unwrap() error { return errUnreachable }

type relayError struct {
	Status int
	detail string
	Reason string // a failure category the relay names, such as challenge_failed
}

func (e *relayError) Error() string {
	return "Relay returned HTTP " + itoa(e.Status) + "." + e.detail
}

// Object calls the relay and expects a JSON object back.
func (c *Client) Object(endpoint string, payload any, timeout time.Duration) (map[string]any, error) {
	v, err := c.Call(endpoint, payload, timeout)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("Relay returned an unexpected response.")
	}
	return m, nil
}

func ridPath(rid, suffix string) (string, error) {
	if !p.RID.MatchString(rid) {
		return "", fail("Expected the 32-character request ID from a send or inbox.")
	}
	return "/v1/tasks/" + rid + suffix, nil
}

// tailscaleDNS is Tailscale's own resolver. It answers on every tailnet machine, even with Tailscale DNS turned off.
var tailscaleDNS = "100.100.100.100:53"

// onTailnet reports whether host is a Tailscale MagicDNS name.
func onTailnet(host string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), ".ts.net")
}

// tailscaleResolver asks only Tailscale's resolver.
func tailscaleResolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", tailscaleDNS)
	}}
}

// lookupHost resolves host. A *.ts.net name the system cannot resolve (servers often run Tailscale
// with DNS off) is asked of Tailscale's resolver instead, for at most 5 s.
func lookupHost(ctx context.Context, host string) ([]string, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	var dnsErr *net.DNSError
	if err == nil || !errors.As(err, &dnsErr) || !onTailnet(host) {
		return addrs, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if alt, altErr := tailscaleResolver().LookupHost(ctx, host); altErr == nil {
		return alt, nil
	}
	return nil, err
}

// dialRelay dials as Go normally does (racing IPv6 and IPv4). Only when the system cannot resolve a
// *.ts.net name does it dial again through Tailscale's resolver. A relay machine that is asleep never
// refuses the connection, so each attempt gives up after 10 s.
func dialRelay(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, network, addr)
	var dnsErr *net.DNSError
	host, _, _ := net.SplitHostPort(addr)
	if err == nil || !errors.As(err, &dnsErr) || !onTailnet(host) {
		return c, err
	}
	d.Resolver = tailscaleResolver()
	if c, altErr := d.DialContext(ctx, network, addr); altErr == nil {
		return c, nil
	}
	return nil, err
}
