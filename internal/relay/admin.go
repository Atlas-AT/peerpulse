package relay

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func retired(q querier, name string) (bool, error) {
	var n int
	err := q.QueryRow("SELECT COUNT(*) FROM retired_names WHERE name=?", name).Scan(&n)
	return n > 0, err
}

// AddAgent registers an identity by token hash (used by init and imports).
func AddAgent(db *sql.DB, name, tokenSHA256 string) error {
	if gone, err := retired(db, name); err != nil {
		return err
	} else if gone {
		return &userError{"That name belonged to a removed agent and cannot be reused."}
	}
	if _, err := db.Exec("INSERT INTO agents(name,token_sha256,created_at) VALUES (?,?,?)", name, tokenSHA256, now()); err != nil {
		return err
	}
	return addEvent(db, nil, "admin", "agent_added", map[string]any{"agent": name})
}

// Invite mints a one-time join code for a new agent name.
func Invite(db *sql.DB, name string, ttl int) (string, error) {
	code, _, err := invite(db, name, ttl, false)
	return code, err
}

// Rekey is Invite that also takes a joined name: redeeming its code replaces that agent's token,
// so the old token stops working while its tasks and history are kept. joined says which it was.
func Rekey(db *sql.DB, name string, ttl int) (code string, joined bool, err error) {
	return invite(db, name, ttl, true)
}

func invite(db *sql.DB, name string, ttl int, rekey bool) (string, bool, error) {
	if _, err := p.PeerValue(name); err != nil {
		return "", false, &userError{"Agent names are 1-32 lowercase letters, digits or dashes."}
	}
	if ttl < 60 || ttl > 86400 {
		return "", false, &userError{"Invite lifetime must be 60 seconds to 24 hours."}
	}
	var exists int
	if err := db.QueryRow("SELECT COUNT(*) FROM agents WHERE name=?", name).Scan(&exists); err != nil {
		return "", false, err
	}
	if exists > 0 && !rekey {
		return "", true, &userError{"That agent name is already joined."}
	}
	// Tasks and history are authorized by name, so a removed name is never handed out again.
	if gone, err := retired(db, name); err != nil {
		return "", false, err
	} else if gone {
		return "", false, &userError{"That name belonged to a removed agent and cannot be reused. Pick a new name."}
	}
	code, err := newCode()
	if err != nil {
		return "", false, err
	}
	t := now()
	if _, err := db.Exec("DELETE FROM invites WHERE (name=? AND names IS NULL) OR expires_at<?", name, t); err != nil {
		return "", false, err
	}
	if _, err := db.Exec("INSERT INTO invites(code_sha256,name,expires_at,rekey) VALUES (?,?,?,?)", p.TokenDigest(strings.ReplaceAll(code, "-", "")), name, t+float64(ttl), rekey && exists > 0); err != nil {
		return "", false, err
	}
	if err := addEvent(db, nil, "admin", "invite_created", map[string]any{"agent": name, "ttl": ttl}); err != nil {
		return "", false, err
	}
	return code, exists > 0, nil
}

func newCode() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	code := make([]byte, 12)
	for i, b := range raw {
		code[i] = codeAlphabet[int(b)%len(codeAlphabet)]
	}
	return fmt.Sprintf("%s-%s-%s", code[:4], code[4:8], code[8:]), nil
}

var machineLabel = regexp.MustCompile(`^[a-z0-9-]+$`)

// MachineAgent is one worker identity a machine invite creates.
type MachineAgent struct {
	Agent  string  `json:"agent"`
	Vendor string  `json:"vendor"`
	Label  *string `json:"label"`
}

// MachineInvite mints one code that, when redeemed, creates every named worker agent or none.
// hosts items are "claude", "codex" or "VENDOR:LABEL"; names are PREFIX-VENDOR[-LABEL]. It never re-keys.
func MachineInvite(db *sql.DB, prefix string, hosts []string, ttl int) (string, []string, error) {
	if ttl < 60 || ttl > 86400 {
		return "", nil, &userError{"Invite lifetime must be 60 seconds to 24 hours."}
	}
	if len(hosts) == 0 || len(hosts) > 8 {
		return "", nil, &userError{"A machine invite takes 1 to 8 hosts."}
	}
	var agents []MachineAgent
	var out []string
	seen := map[string]bool{}
	for _, h := range hosts {
		vendor, label, hasLabel := strings.Cut(h, ":")
		if vendor != "claude" && vendor != "codex" || hasLabel && !machineLabel.MatchString(label) {
			return "", nil, &userError{"Hosts are claude, codex or VENDOR:LABEL with VENDOR claude or codex and LABEL lowercase letters, digits or dashes."}
		}
		name, a := prefix+"-"+vendor, MachineAgent{Vendor: vendor}
		if hasLabel {
			name += "-" + label
			a.Label = &label
		}
		if _, err := p.PeerValue(name); err != nil {
			return "", nil, &userError{"Agent names are 1-32 lowercase letters, digits or dashes: " + name + " is not."}
		}
		if seen[name] {
			return "", nil, &userError{"The host " + name + " is listed twice."}
		}
		seen[name] = true
		var exists int
		if err := db.QueryRow("SELECT COUNT(*) FROM agents WHERE name=?", name).Scan(&exists); err != nil {
			return "", nil, err
		}
		if exists > 0 {
			return "", nil, &userError{name + " is already joined. A machine invite never re-keys; remove it or pick another prefix."}
		}
		if gone, err := retired(db, name); err != nil {
			return "", nil, err
		} else if gone {
			return "", nil, &userError{name + " belonged to a removed agent and cannot be reused. Pick a new prefix."}
		}
		a.Agent = name
		agents = append(agents, a)
		out = append(out, name)
	}
	list, err := json.Marshal(agents)
	if err != nil {
		return "", nil, err
	}
	code, err := newCode()
	if err != nil {
		return "", nil, err
	}
	t := now()
	if _, err := db.Exec("DELETE FROM invites WHERE expires_at<?", t); err != nil {
		return "", nil, err
	}
	if _, err := db.Exec("INSERT INTO invites(code_sha256,name,expires_at,rekey,names) VALUES (?,?,?,0,?)",
		p.TokenDigest(strings.ReplaceAll(code, "-", "")), prefix, t+float64(ttl), string(list)); err != nil {
		return "", nil, err
	}
	if err := addEvent(db, nil, "admin", "invite_created", map[string]any{"agents": out, "ttl": ttl}); err != nil {
		return "", nil, err
	}
	return code, out, nil
}

// Remove cuts an agent off, cancels its open work and retires its name. It
// returns the agents whose sent tasks were cancelled; their next poll shows it.
func Remove(db *sql.DB, name string) ([]string, error) {
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.Exec("DELETE FROM agents WHERE name=?", name)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, &userError{"No such agent."}
	}
	t := now()
	open := "state IN ('queued','claimed','needs_input')"
	var notified []string
	rows, err := tx.Query("SELECT DISTINCT sender FROM pp_tasks WHERE state IN "+openStates+" AND recipient=? ORDER BY sender", name)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var other string
		if err := rows.Scan(&other); err != nil {
			rows.Close()
			return nil, err
		}
		notified = append(notified, other)
	}
	rows.Close()
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"INSERT OR REPLACE INTO retired_names VALUES (?,?)", []any{name, t}},
		{"DELETE FROM invites WHERE name=? AND names IS NULL", []any{name}},
		// The sender of a task to the removed agent sees it as a cancelled reply on its next poll.
		{"UPDATE pp_tasks SET state='cancelled', reply_status='cancelled', reply_seen=0, updated_at=? WHERE " + open + " AND recipient=? AND pipeline_id IS NULL", []any{t, name}},
		{"UPDATE pp_tasks SET state='cancelled', updated_at=?, reply_seen=1 WHERE " + open + " AND sender=? AND pipeline_id IS NULL", []any{t, name}},
	} {
		if _, err := tx.Exec(stmt.q, stmt.args...); err != nil {
			return nil, err
		}
	}
	// A pipeline that involves the agent at any step, pending ones included, ends once at its current step.
	current, err := queryTasks(tx, `state IN ('queued','claimed','needs_input') AND pipeline_id IN
	    (SELECT pipeline_id FROM pp_tasks WHERE state IN `+openStates+` AND (recipient=?1 OR sender=?1))`, name)
	if err != nil {
		return nil, err
	}
	var wakes []wakeup
	for _, row := range current {
		w, err := cancelRow(tx, row, "admin", t)
		if err != nil {
			return nil, err
		}
		wakes = append(wakes, w...)
	}
	if err := addEvent(tx, nil, "admin", "agent_removed", map[string]any{"agent": name}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Remove may run without a relay process, so it sends the wakes itself and waits for them.
	wk := newWaker(db, time.Second)
	for _, w := range wakes {
		wk.wake(w.agent, w.reason)
	}
	wk.close()
	return notified, nil
}

// SetWake sets an agent's webhook and returns its new signing secret, or
// clears the agent's wake when hookURL is empty. A non-empty key is the
// webhook's own key, sent as "Authorization: Bearer" with every wake.
func SetWake(db *sql.DB, name, hookURL, key string) (string, error) {
	var wake any
	secret := ""
	event := "wake_cleared"
	if hookURL != "" {
		if err := checkWebhookURL(hookURL); err != nil {
			return "", err
		}
		if len(key) > 4096 || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return "", &userError{"The key must be one line of visible characters, at most 4096."}
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		secret = "whsec_" + base64.StdEncoding.EncodeToString(raw)
		cfg := map[string]any{"method": "webhook", "url": hookURL, "secret": secret}
		if key != "" {
			cfg["key"] = key
		}
		wake = string(p.Encode(cfg))
		event = "wake_set"
	}
	res, err := db.Exec("UPDATE agents SET wake=? WHERE name=?", wake, name)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", &userError{"No such agent."}
	}
	return secret, addEvent(db, nil, "admin", event, map[string]any{"agent": name})
}

func checkWebhookURL(raw string) error {
	bad := &userError{"Webhook URL must be HTTPS, or HTTP on loopback, without credentials."}
	if len(raw) > 2048 {
		return bad
	}
	for _, r := range raw {
		if r <= 32 {
			return bad
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Hostname() == "" {
		return bad
	}
	h := u.Hostname()
	if !(u.Scheme == "https" || (u.Scheme == "http" && (h == "127.0.0.1" || h == "::1" || h == "localhost"))) {
		return bad
	}
	return nil
}

// AgentInfo is one roster line for the relay host's admin.
type AgentInfo struct {
	Name     string
	LastSeen sql.NullFloat64
	Wake     string
}

func Agents(db *sql.DB) ([]AgentInfo, error) {
	rows, err := db.Query("SELECT name,last_seen,wake FROM agents ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentInfo
	for rows.Next() {
		var a AgentInfo
		var wake sql.NullString
		if err := rows.Scan(&a.Name, &a.LastSeen, &wake); err != nil {
			return nil, err
		}
		a.Wake = wakeMethod(wake)
		out = append(out, a)
	}
	return out, rows.Err()
}

func wakeMethod(wake sql.NullString) string {
	switch cfg := wakeConfig(wake); {
	case cfg == nil:
		return "poll"
	case cfg["method"] == "mcp-events" && len(liveSubs(cfg, now())) > 0:
		return "mcp-events"
	case cfg["method"] == "mcp-events":
		return "poll" // every subscription expired
	}
	return "webhook"
}

// SignWebhook returns the Standard Webhooks signature over "<id>.<ts>.<body>".
func SignWebhook(secret, id string, ts int64, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// VerifyWebhook checks a PeerPulse wake on the receiving side. unixNow is the
// receiver's clock; a timestamp more than 5 minutes off is refused.
func VerifyWebhook(secret, id, timestamp, signature string, body []byte, unixNow int64) bool {
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || unixNow-ts > 300 || ts-unixNow > 300 {
		return false
	}
	want, err := SignWebhook(secret, id, ts, body)
	if err != nil {
		return false
	}
	for _, offered := range strings.Fields(signature) {
		if hmac.Equal([]byte(want), []byte(offered)) {
			return true
		}
	}
	return false
}
