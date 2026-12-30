package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// HTTPRelay calls the relay directly, with no outbox: progress, release and reply reach the relay
// live or fail, so a worker always learns of a cancel or a re-handout.
// Dial, when set, dials the relay (the CLI's, with its tailnet DNS fallback).
type HTTPRelay struct {
	URL, Token string
	Dial       func(ctx context.Context, network, addr string) (net.Conn, error)
}

// RelayError is a non-200 answer. State is the relay's "state" field, such as "cancelled".
type RelayError struct {
	Status     int
	Msg, State string
}

func (e *RelayError) Error() string {
	return fmt.Sprintf("relay returned HTTP %d: %s", e.Status, e.Msg)
}

// Object GETs endpoint when payload is nil and POSTs it otherwise. Proxies and redirects are not
// followed: the relay is reached over a private route.
func (r HTTPRelay) Object(endpoint string, payload any, timeout time.Duration) (map[string]any, error) {
	origin, err := p.CheckURL(r.URL)
	if err != nil {
		return nil, err
	}
	method, body := "GET", io.Reader(nil)
	if payload != nil {
		method, body = "POST", bytes.NewReader(p.Encode(payload))
	}
	req, err := http.NewRequest(method, origin+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	client := &http.Client{Timeout: timeout, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: r.Dial},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, p.MaxBody+1))
	if err != nil || len(raw) > p.MaxBody {
		return nil, errors.New("relay response was cut short or too large")
	}
	v, _ := p.ParseJSON(raw)
	m, ok := v.(map[string]any)
	if resp.StatusCode != 200 {
		msg, _ := m["error"].(string)
		state, _ := m["state"].(string)
		return nil, &RelayError{resp.StatusCode, msg, state}
	}
	if !ok {
		return nil, errors.New("relay returned an unexpected response")
	}
	return m, nil
}

// PublicRefusal is the fixed reason a worker whose relay reports public mode is not served, logged
// by the supervisor and shown by work --list. There is no override.
const PublicRefusal = "the relay is in public mode (reachable from the internet), and workers refuse public-mode relays"

// RelayPublic reads the relay's mode from its doctor. An error means the mode is unknown.
func RelayPublic(rl Relay, timeout time.Duration) (bool, error) {
	m, err := rl.Object("/v1/doctor", nil, timeout)
	if err != nil {
		return false, err
	}
	switch m["mode"] {
	case nil:
		return false, nil
	case "public":
		return true, nil
	}
	return false, errors.New("the relay reported an unknown mode")
}

// ErrPublicRelay is CheckPrivateRelay's answer for a relay in public mode.
var ErrPublicRelay = errors.New("the relay is in public mode")

// privateDenial is how a private relay refuses a call without a token; a public one says only "Unauthorized.".
const privateDenial = "Identity not accepted. Check the agent config."

// CheckPrivateRelay is nil only when the relay refuses a call without a token exactly as a private
// relay does; it needs no token, so work --join can ask before redeeming. Any other answer fails closed.
func CheckPrivateRelay(rl HTTPRelay, timeout time.Duration) error {
	rl.Token = ""
	_, err := rl.Object("/v1/doctor", nil, timeout)
	var re *RelayError
	switch {
	case errors.As(err, &re) && re.Status == 401 && re.Msg == privateDenial:
		return nil
	case errors.As(err, &re) && re.Status == 401 && re.Msg == "Unauthorized.":
		return ErrPublicRelay
	case err == nil:
		return errors.New("the relay answered without a token")
	}
	return err
}
