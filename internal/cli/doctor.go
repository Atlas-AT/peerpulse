package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// check is one step of doctor. Fix is plain words for the owner, set on failure
// and on an identity check that passes with a warning.
type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

const (
	fixResolve = "This machine cannot find the relay's name. Check that Tailscale is running and signed in here."
	fixConnect = "The relay's name was found but nothing answered on that port. Check that the relay machine is awake and that your tailnet policy lets this machine reach it."
	fixLocal   = "Nothing answered on that port on this computer: the relay is not running here. Run peerpulse doctor --host."
	fixTLS     = "Something answered but could not prove it is the relay. Another program may be using that port on the relay machine, or HTTPS certificates are off for the tailnet. Run peerpulse doctor --host on the relay machine."
	fixHealth  = "A web server answered but it is not a PeerPulse relay. Check the address and port."
	fixGateway = "The relay machine answered but the relay program is not running. Run peerpulse doctor --host on the relay machine."
	fixSlow    = "The relay machine accepted the connection but did not answer in time. Try again in a minute; if it keeps happening, run peerpulse doctor --host on the relay machine."
	fixSignIn  = "The relay is reachable but did not accept this agent's token. Ask the owner for a new code: peerpulse add NAME."
)

const dialTimeout = 5 * time.Second

// healthTimeout is how long the health step waits for the relay; a variable so tests can shorten it.
var healthTimeout = short

// identityCheck passes, but warns when the permissions of the config file, which holds the token, include other users.
// It does not fail: an agent with such a file still works, and some hosts mount secrets this way.
func identityCheck(id *identity) check {
	c := check{Name: "identity", OK: true, Detail: "using " + id.Source}
	if id.Path == "" || runtime.GOOS == "windows" { // Windows has no Unix modes
		return c
	}
	if fi, err := os.Stat(id.Path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		c.Detail += "; warning: " + id.Path + " holds this agent's token, but its permissions are not limited to you"
		c.Fix = "Make it private: chmod 600 " + shellQuote(id.Path)
	}
	return c
}

// runChecks tests the way from this machine to the relay, step by step, and stops after
// the first step that fails. It also returns what /v1/doctor said when the sign-in step passed.
func runChecks(id *identity) (checks []check, doctor map[string]any) {
	checks = []check{identityCheck(id)}
	step := func(name, detail, fix string, err error) bool {
		c := check{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			c.Detail, c.Fix = err.Error(), fix
		}
		checks = append(checks, c)
		return err == nil
	}
	origin, err := p.CheckURL(id.URL)
	if !step("address", origin, "Check the relay address in your agent config.", err) {
		return
	}
	u, _ := url.Parse(origin)
	host, port := u.Hostname(), u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*dialTimeout) // resolve, connect and TLS, as when each had dialTimeout
	defer cancel()
	if net.ParseIP(host) == nil {
		_, err = lookupHost(ctx, host)
	}
	if !step("resolve", host, fixResolve, err) {
		return
	}
	conn, err := dialRelay(ctx, "tcp", net.JoinHostPort(host, port))
	if err == nil {
		conn.Close()
	}
	fix := fixConnect
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		fix = fixLocal
	}
	if !step("connect", "port "+port+" answered", fix, err) {
		return
	}
	if u.Scheme == "https" {
		raw, err := dialRelay(ctx, "tcp", net.JoinHostPort(host, port))
		if err == nil {
			conn := tls.Client(raw, &tls.Config{ServerName: host})
			err = conn.HandshakeContext(ctx)
			conn.Close()
		}
		if !step("tls", "certificate accepted", fixTLS, err) {
			return
		}
	}
	c := &Client{}
	v, err := c.send(id, "/healthz", nil, healthTimeout)
	if m, _ := v.(map[string]any); err == nil && m["status"] != "ok" {
		err = errors.New("The address did not answer like a PeerPulse relay.")
	}
	fix = fixHealth
	if ge := (*gatewayError)(nil); errors.As(err, &ge) {
		fix = fixGateway
	} else if errors.Is(err, errUnreachable) {
		fix = fixSlow
	}
	if !step("health", "relay answered", fix, err) {
		return
	}
	v, err = c.send(id, "/v1/doctor", nil, short)
	fix = ""
	if re := (*relayError)(nil); errors.As(err, &re) && (re.Status == 401 || re.Status == 403) {
		fix = fixSignIn
	}
	if !step("sign-in", "token accepted", fix, err) {
		return
	}
	doctor, _ = v.(map[string]any)
	detail := "nothing queued"
	if dir, err := outboxDir(id); err == nil {
		if names := pending(dir, false); len(names) > 0 {
			detail = fmt.Sprintf("%d queued", len(names))
			if ns, err := parseQueuedNanos(names[0]); err == nil {
				detail += fmt.Sprintf(", oldest %d seconds old", int(time.Since(time.Unix(0, ns)).Seconds()))
			}
		}
	}
	step("outbox", detail, "", nil)
	return
}

// wire shapes checks for p.Encode, which takes only generic maps and slices.
func wire(checks []check) []any {
	out := []any{}
	for _, c := range checks {
		m := map[string]any{"name": c.Name, "ok": c.OK, "detail": c.Detail}
		if c.Fix != "" {
			m["fix"] = c.Fix
		}
		out = append(out, m)
	}
	return out
}

func parseQueuedNanos(name string) (int64, error) {
	var ns int64
	_, err := fmt.Sscan(strings.SplitN(name, "-", 2)[0], &ns)
	return ns, err
}

func cmdDoctor(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue, "peer": flagValue, "host": flagBool}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	if a.has("host") {
		return cmdDoctorHost(e)
	}
	id, err := resolveIdentity(a)
	if err != nil {
		res := map[string]any{"ok": false, "checks": wire([]check{{Name: "identity", Detail: err.Error(),
			Fix: "Join first: peerpulse join CODE --relay URL"}})}
		if ws := workerChecks(); ws != nil {
			res["workers"] = ws
		}
		e.emit(res)
		return exitCode(1)
	}
	checks, result := runChecks(id)
	ok := checks[len(checks)-1].OK
	if !ok {
		res := map[string]any{"ok": false, "identity_source": id.Source, "checks": wire(checks)}
		if ws := workerChecks(); ws != nil {
			res["workers"] = ws
		}
		e.emit(res)
		return exitCode(1)
	}
	if peer := a.str("peer", ""); peer != "" {
		if _, err := p.PeerValue(peer); err != nil {
			return err
		}
		found := false
		peers, _ := result["peers"].([]any)
		for _, v := range peers {
			found = found || v == peer
		}
		if !found {
			return fail("Relay is reachable but peer is not registered.")
		}
	}
	result["ok"], result["identity_source"], result["checks"] = true, id.Source, wire(checks)
	if ws := workerChecks(); ws != nil {
		result["workers"] = ws
	}
	result["next"] = "Reachable and identified. Use `peerpulse wait` or `peerpulse listen` to pick up work."
	e.emit(result)
	return nil
}

// cmdDoctorHost checks, on the relay machine, what init set up; it stops after the first failing check.
func cmdDoctorHost(e *env) error {
	var checks []check
	step := func(name, detail, fix string, err error) bool {
		c := check{Name: name, OK: err == nil, Detail: detail}
		if err != nil {
			c.Detail, c.Fix = err.Error(), fix
		}
		checks = append(checks, c)
		return err == nil
	}
	result := map[string]any{}
	path, _ := hostStatePath()
	st, err := loadHostState()
	if step("host-state", path, "Run peerpulse init on this machine.", err) {
		result["mode"] = st.Mode
		publishDetail := "Tailscale Serve publishes port " + itoa(st.PublishedPort)
		publishFix := "Tailscale Serve no longer publishes the relay. Run peerpulse init again on this machine, with the same flags as before."
		if st.Mode == "public" {
			publishDetail = "Tailscale Funnel publishes port " + itoa(st.PublishedPort) + ", reachable from the public internet"
			publishFix = "Tailscale Funnel no longer publishes the relay. Run peerpulse init --public again on this machine."
		}
		status := serviceStatus(st.Service)
		out, err := run.Run(status[0], status[1:]...)
		if text := strings.TrimSpace(out); err != nil && text != "" {
			err = errors.New(text)
		}
		if step("service", st.Service+" service is running", "The relay service is not running. Run peerpulse init again on this machine, with the same flags as before.", err) &&
			(st.Mode != "public" || step("hardened", "the relay refuses unauthenticated calls, as in public mode",
				"Stop the other relay, then run peerpulse init --public again on this machine.", hardened(st))) &&
			(st.Mode == "local" || step("publish", publishDetail, publishFix, published(st))) {
			step("published-address", st.URL+" answered", "The relay did not answer at its address. "+fixCerts, fetchHealth(st.URL))
		}
	}
	ok := checks[len(checks)-1].OK
	result["ok"], result["checks"] = ok, wire(checks)
	e.emit(result)
	if !ok {
		return exitCode(1)
	}
	return nil
}

// hardened is nil when the relay on this machine's relay port runs in public mode.
func hardened(st *hostState) error {
	err := probePublic("http://127.0.0.1:" + itoa(st.RelayPort))
	if errors.Is(err, errNotPublic) {
		return errors.New(notPublic(st.RelayPort, false))
	}
	return err
}

// published is nil when Tailscale Serve still sends the published port to the relay.
func published(st *hostState) error {
	tsSocket = st.TailscaleSocket
	tsBin, err := tailscaleCmd()
	if err != nil {
		return err
	}
	cfg, err := serveStatus(tsBin)
	if err != nil {
		return err
	}
	u, err := url.Parse(st.URL)
	if err != nil {
		return err
	}
	host := u.Hostname() + ":" + itoa(st.PublishedPort)
	if !cfg.relayOn(u.Hostname(), st.PublishedPort, st.RelayPort) {
		return errors.New("Tailscale Serve does not send port " + itoa(st.PublishedPort) + " to the relay")
	}
	if st.Mode == "public" && !cfg.AllowFunnel[host] {
		return errors.New("Tailscale Funnel is off for port " + itoa(st.PublishedPort))
	}
	return nil
}
