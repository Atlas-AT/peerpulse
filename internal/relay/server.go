package relay

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// Options configures a relay.
type Options struct {
	Lease        time.Duration // claim lease; a silent claim goes back to the queue
	Expiry       time.Duration // default task lifetime
	WakeDebounce time.Duration // minimum gap between webhook wakes per agent
	// CallbackClient replaces the public-address-only client used for
	// agent-registered callbacks. Tests use it to reach loopback.
	CallbackClient *http.Client
	SweepEvery     time.Duration
	MaxAttempts    int  // lapses and releases before a task fails instead of being handed out again
	Public         bool // reachable from the internet (Tailscale Funnel): stricter limits, terse refusals
	// Containment caps on new tasks, in both modes (zero means the default). Not quotas.
	MaxRate  int // new tasks per sender per rolling minute, counting every pipeline step
	MaxOpen  int // unfinished tasks per sender, pending pipeline steps included
	MaxQueue int // queued tasks waiting for one recipient
}

func (o *Options) defaults() {
	if o.Lease <= 0 {
		o.Lease = 30 * time.Minute
	}
	if o.Expiry <= 0 {
		o.Expiry = 24 * time.Hour
	}
	if o.WakeDebounce <= 0 {
		o.WakeDebounce = 10 * time.Second
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.SweepEvery <= 0 {
		o.SweepEvery = 5 * time.Second
	}
	if o.MaxRate <= 0 {
		o.MaxRate = 120
	}
	if o.MaxOpen <= 0 {
		o.MaxOpen = 1000
	}
	if o.MaxQueue <= 0 {
		o.MaxQueue = 1000
	}
}

// Server is one relay instance.
type Server struct {
	db    *sql.DB
	opts  Options
	waker *waker
	http  *http.Server
	ln    net.Listener

	mu       sync.Mutex
	changed  chan struct{}
	failures map[string][]time.Time
	stop     chan struct{}
	stopOnce sync.Once
}

// Listen opens the database and binds 127.0.0.1:port (0 picks a free port).
func Listen(dbPath string, port int, opts Options) (*Server, error) {
	opts.defaults()
	db, err := OpenStore(dbPath)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &Server{db: db, opts: opts, waker: newWaker(db, opts.WakeDebounce), ln: ln,
		changed: make(chan struct{}), stop: make(chan struct{}), failures: map[string][]time.Time{}}
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 60 * time.Second,
		WriteTimeout: 90 * time.Second, MaxHeaderBytes: 16 << 10}
	if opts.CallbackClient != nil {
		s.waker.callbacks = opts.CallbackClient
	}
	return s, nil
}

func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *Server) DB() *sql.DB { return s.db }

// Serve runs until Close.
func (s *Server) Serve() error {
	go func() {
		t := time.NewTicker(s.opts.SweepEvery)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.sweep()
			}
		}
	}()
	err := s.http.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close ends held polls at once, lets calls in flight finish, and closes the store.
func (s *Server) Close() {
	s.stopOnce.Do(func() {
		close(s.stop)
		s.notify()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.http.Shutdown(ctx)
		s.waker.close()
		s.db.Close()
	})
}

func (s *Server) notify() {
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *Server) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

type wakeup struct{ agent, reason string }

// sweep requeues claims whose lease lapsed and expires overdue work.
func (s *Server) sweep() {
	s.mu.Lock()
	for k, ts := range s.failures {
		if stamp().Sub(ts[len(ts)-1]) >= time.Minute {
			delete(s.failures, k)
		}
	}
	s.mu.Unlock()
	t := now()
	var wakes []wakeup
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	// A relay that slept (laptop lid closed) must not charge that time to leases or expiry.
	var last float64
	if err := tx.QueryRow("SELECT COALESCE((SELECT value FROM meta WHERE key='last_sweep'),0)").Scan(&last); err != nil {
		return
	}
	if gap := t - last; last > 0 && gap > math.Max(10*s.opts.SweepEvery.Seconds(), 60) {
		if _, err := tx.Exec("UPDATE pp_tasks SET lease_until=lease_until+? WHERE state='claimed'", gap); err != nil {
			return
		}
		if _, err := tx.Exec("UPDATE pp_tasks SET expires_at=expires_at+? WHERE state IN "+openStates, gap); err != nil {
			return
		}
		if _, err := tx.Exec("UPDATE pipelines SET deadline=deadline+? WHERE state='running'", gap); err != nil {
			return
		}
		if addEvent(tx, nil, "relay", "relay_resumed", map[string]any{"gap_seconds": int64(gap)}) != nil {
			return
		}
	}
	if _, err := tx.Exec("INSERT INTO meta(key,value) VALUES('last_sweep',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", t); err != nil {
		return
	}
	lapsed, err := queryTasks(tx, "state='claimed' AND COALESCE(lease_until,0)<?", t)
	if err != nil {
		return
	}
	for _, r := range lapsed {
		if addEvent(tx, r.ID, "relay", "lease_expired", nil) != nil {
			return
		}
		w, err := requeueOrFail(tx, r, t, s.opts.MaxAttempts)
		if err != nil {
			return
		}
		wakes = append(wakes, w...)
	}
	overdue, err := queryTasks(tx, "state IN ('queued','claimed','needs_input') AND expires_at<?", t)
	if err != nil {
		return
	}
	// A pipeline past its deadline ends at the step it is on, whatever that step's own expiry.
	late, err := queryTasks(tx, `state IN ('queued','claimed','needs_input') AND expires_at>=? AND pipeline_id IN
	    (SELECT id FROM pipelines WHERE state='running' AND deadline<?)`, t, t)
	if err != nil {
		return
	}
	for _, r := range append(overdue, late...) {
		if _, err := tx.Exec(`UPDATE pp_tasks SET state='expired', reply_status='expired', reply_seen=0, lease_until=NULL,
		         updated_at=? WHERE id=?`, t, r.ID); err != nil {
			return
		}
		if addEvent(tx, r.ID, "relay", "expired", nil) != nil {
			return
		}
		w, err := endTask(tx, r, "expired", t)
		if err != nil {
			return
		}
		wakes = append(append(wakes, wakeup{r.Sender, "reply"}), w...)
	}
	if _, err := tx.Exec("DELETE FROM invites WHERE expires_at<?", t); err != nil {
		return
	}
	if tx.Commit() != nil || len(wakes) == 0 {
		return
	}
	s.notify()
	for _, w := range wakes {
		s.waker.wake(w.agent, w.reason)
	}
}

// requeueOrFail ends a handout that produced no reply. Lapses and releases count toward max;
// answering a question does not. Under the cap the task goes back to the queue with attempt+1.
// A failure at the cap ends the row's pipeline too.
func requeueOrFail(tx *sql.Tx, row *task, t float64, max int) ([]wakeup, error) {
	var lapses int
	if err := tx.QueryRow("SELECT lapses+1 FROM pp_tasks WHERE id=?", row.ID).Scan(&lapses); err != nil {
		return nil, err
	}
	if lapses < max {
		_, err := tx.Exec(`UPDATE pp_tasks SET state='queued', attempt=attempt+1, lapses=?, lease_until=NULL, progress=NULL,
		    progress_at=NULL, updated_at=? WHERE id=?`, lapses, t, row.ID)
		return []wakeup{{row.Recipient, "task"}}, err
	}
	result := string(p.Encode(map[string]any{"note": fmt.Sprintf("The task was handed out %d times without a reply.", max), "files": []any{}}))
	if _, err := tx.Exec(`UPDATE pp_tasks SET state='failed', reply_status='failed', result=?, lapses=?, lease_until=NULL,
	    progress=NULL, progress_at=NULL, reply_seen=0, updated_at=? WHERE id=?`, result, lapses, t, row.ID); err != nil {
		return nil, err
	}
	w, err := endTask(tx, row, "failed", t)
	return append([]wakeup{{row.Sender, "reply"}}, w...), err
}

// httpError is an answer with a specific status; a non-empty state or reason is added to the body.
type httpError struct {
	status int
	msg    string
	state  string
	reason string
}

func (e *httpError) Error() string { return e.msg }

func fail(status int, msg string) error { return &httpError{status: status, msg: msg} }

func (s *Server) output(w http.ResponseWriter, status int, value any) {
	data := p.Encode(value)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	w.Write(data)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	result, wakes, err := s.dispatch(r)
	if err == nil {
		s.output(w, 200, result)
		if len(wakes) > 0 {
			s.notify()
			for _, wk := range wakes {
				s.waker.wake(wk.agent, wk.reason)
			}
		}
		return
	}
	var he *httpError
	var pe *p.Error
	switch {
	case errors.As(err, &he):
		body := map[string]any{"error": he.msg}
		if he.state != "" {
			body["state"] = he.state
		}
		if he.reason != "" {
			body["reason"] = he.reason
		}
		s.output(w, he.status, body)
	case errors.As(err, &pe):
		s.output(w, 400, map[string]any{"error": "Invalid task, reply, or attachment content."})
	default:
		// Storage errors never carry request content to the client or a log.
		s.output(w, 503, map[string]any{"error": "Relay storage is unavailable."})
	}
}

func (s *Server) dispatch(r *http.Request) (any, []wakeup, error) {
	badMethod := r.Method != "GET" && r.Method != "POST"
	if badMethod && !s.opts.Public {
		return nil, nil, fail(404, "Not found.")
	}
	if r.URL.Path == "/healthz" && r.Method == "GET" {
		return map[string]any{"status": "ok"}, nil, nil
	}
	if r.URL.Path == "/v1/join" && r.Method == "POST" {
		v, err := s.join(r)
		return v, nil, err
	}
	name, err := s.identity(r)
	if err != nil {
		return nil, nil, err
	}
	if badMethod {
		return nil, nil, fail(404, "Not found.")
	}
	return s.route(name, r)
}

func (s *Server) body(r *http.Request) (map[string]any, error) {
	if len(r.TransferEncoding) > 0 || len(r.Header.Values("Content-Length")) != 1 {
		return nil, fail(400, "Expected a single content length.")
	}
	size := r.ContentLength
	if size <= 0 || size > p.MaxBody {
		return nil, fail(413, "Request body too large or empty.")
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return nil, fail(415, "Expected JSON.")
	}
	raw := make([]byte, size)
	if _, err := io.ReadFull(r.Body, raw); err != nil {
		return nil, fail(400, "Request body was cut short.")
	}
	v, err := p.ParseJSON(raw)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fail(400, "Expected a JSON object.")
	}
	return m, nil
}

func (s *Server) identity(r *http.Request) (string, error) {
	header := r.Header.Get("Authorization")
	token := strings.TrimPrefix(header, "Bearer ")
	denied := fail(401, "Identity not accepted. Check the agent config.")
	caller := callerKey(r)
	tooMany := fail(429, "Too many requests. Wait a minute.")
	if s.opts.Public {
		// Rate refusals come before the database is read.
		if s.tooMany("signin", caller, 20) {
			return "", tooMany
		}
		denied = fail(401, "Unauthorized.")
	}
	refuse := func() (string, error) {
		if s.opts.Public {
			s.noteFailure("signin", caller)
		}
		return "", denied
	}
	if !strings.HasPrefix(header, "Bearer ") || !p.Token.MatchString(token) {
		return refuse()
	}
	// Hashed only once the header has the shape of a token; the ceiling is keyed on the hash.
	digest := p.TokenDigest(token)
	if s.opts.Public && s.tooMany("token", digest, 240) {
		return "", tooMany
	}
	rows, err := s.db.Query("SELECT name, token_sha256 FROM agents")
	if err != nil {
		return "", err
	}
	found := ""
	for rows.Next() {
		var name, expected string
		if rows.Scan(&name, &expected) == nil && hmac.Equal([]byte(expected), []byte(digest)) {
			found = name
		}
	}
	rows.Close()
	if found == "" {
		return refuse()
	}
	if s.opts.Public {
		s.noteFailure("token", digest) // every authenticated request counts toward the ceiling
	}
	s.db.Exec("UPDATE agents SET last_seen=? WHERE name=?", now(), found)
	return found, nil
}

// callerKey names the caller for rate limiting: behind a loopback proxy such as
// Tailscale Serve, the last X-Forwarded-For entry; otherwise the peer address.
// An IPv6 caller is keyed on its /64, which one host can usually fill with addresses.
func callerKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
			// Last, not first: the local proxy appends the real peer; earlier entries are client-supplied.
			parts := strings.Split(lines[len(lines)-1], ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				host = last
			}
		}
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return (&net.IPNet{IP: ip.Mask(net.CIDRMask(64, 128)), Mask: net.CIDRMask(64, 128)}).String()
	}
	return host
}

// tooMany reports whether key already has limit recorded failures of kind in the last minute.
func (s *Server) tooMany(kind, key string, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := kind + "|" + key
	var recent []time.Time
	for _, t := range s.failures[k] {
		if stamp().Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(s.failures, k)
	} else {
		s.failures[k] = recent
	}
	return len(recent) >= limit
}

// stamp reads the clock through now() so tests can move it.
func stamp() time.Time { return time.Unix(0, int64(now()*1e9)) }

func (s *Server) noteFailure(kind, key string) {
	s.mu.Lock()
	s.failures[kind+"|"+key] = append(s.failures[kind+"|"+key], stamp())
	s.mu.Unlock()
}

func (s *Server) join(r *http.Request) (any, error) {
	key := callerKey(r)
	if s.tooMany("join", key, 10) {
		return nil, fail(429, "Too many failed joins. Wait a minute.")
	}
	if s.opts.Public {
		// With no invite open there is nothing to guess: refuse without reading the body or counting.
		var open int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM invites WHERE expires_at>=?", now()).Scan(&open); err != nil {
			return nil, err
		}
		if open == 0 {
			return nil, fail(404, "Not found.")
		}
	}
	if r.ContentLength < 1 || r.ContentLength > 1024 {
		return nil, fail(413, "Join requests are small JSON objects.")
	}
	d, err := s.body(r)
	if err != nil {
		return nil, err
	}
	code, ok := d["code"].(string)
	if !ok || len(d) != 1 {
		return nil, fail(400, "Expected only an invite code.")
	}
	code = strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(code, "-", "")))
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var name string
	var rekey bool
	var machine sql.NullString
	digest := p.TokenDigest(code)
	err = tx.QueryRow("SELECT name, rekey, names FROM invites WHERE code_sha256=? AND expires_at>=?", digest, now()).Scan(&name, &rekey, &machine)
	if errors.Is(err, sql.ErrNoRows) {
		s.noteFailure("join", key)
		return nil, fail(403, "Invite code not accepted. Ask the owner for a fresh one.")
	} else if err != nil {
		return nil, err
	}
	if machine.Valid {
		return s.joinMachine(tx, digest, machine.String)
	}
	// Checked in the same transaction, so an invite that outlived a removal cannot bring the name back.
	if gone, err := retired(tx, name); err != nil {
		return nil, err
	} else if gone {
		return nil, fail(403, "That name belonged to a removed agent and cannot be reused. Ask the owner for a new name.")
	}
	token := newToken()
	t := now()
	if _, err := tx.Exec("DELETE FROM invites WHERE code_sha256=?", digest); err != nil {
		return nil, err
	}
	// Only a re-key invite replaces a joined name's token (tasks and history stay with the name);
	// an ordinary one only inserts. The 409 rolls back the transaction, so the invite stays open.
	upsert := " ON CONFLICT(name) DO NOTHING"
	if rekey {
		upsert = " ON CONFLICT(name) DO UPDATE SET token_sha256=excluded.token_sha256, last_seen=excluded.last_seen"
	}
	res, err := tx.Exec("INSERT INTO agents(name,token_sha256,created_at,last_seen) VALUES (?,?,?,?)"+upsert,
		name, p.TokenDigest(token), t, t)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, fail(409, "That name is already joined. Ask the owner for a re-key code.")
	}
	if err := addEvent(tx, nil, name, "joined", nil); err != nil {
		return nil, err
	}
	peers, err := names(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"agent": name, "token": token, "peers": peers}, nil
}

// joinMachine creates every worker of a machine invite in the caller's transaction, insert-only:
// a joined or retired name fails the whole join (the rollback keeps the invite and creates nothing).
func (s *Server) joinMachine(tx *sql.Tx, digest, list string) (any, error) {
	var agents []MachineAgent
	if err := json.Unmarshal([]byte(list), &agents); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("DELETE FROM invites WHERE code_sha256=?", digest); err != nil {
		return nil, err
	}
	t := now()
	out := make([]map[string]any, 0, len(agents))
	for _, a := range agents {
		if gone, err := retired(tx, a.Agent); err != nil {
			return nil, err
		} else if gone {
			return nil, fail(403, "That name belonged to a removed agent and cannot be reused. Ask the owner for a new name.")
		}
		token := newToken()
		res, err := tx.Exec("INSERT INTO agents(name,token_sha256,created_at,last_seen,kind) VALUES (?,?,?,?,'worker') ON CONFLICT(name) DO NOTHING",
			a.Agent, p.TokenDigest(token), t, t)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, fail(409, "That name is already joined. Ask the owner for a re-key code.")
		}
		if err := addEvent(tx, nil, a.Agent, "joined", nil); err != nil {
			return nil, err
		}
		var label any
		if a.Label != nil {
			label = *a.Label
		}
		out = append(out, map[string]any{"agent": a.Agent, "vendor": a.Vendor, "label": label, "token": token})
	}
	peers, err := names(tx)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{"agents": out, "peers": peers}, nil
}

func withReply(t *task) map[string]any {
	out := t.extended()
	out["reply_status"] = nullable(t.ReplyStatus)
	return out
}

func (s *Server) poll(name string, r *http.Request) (any, error) {
	q := r.URL.Query()
	wait := 0
	if v := q.Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fail(400, "wait must be whole seconds.")
		}
		wait = min(max(n, 0), p.MaxWait)
	}
	wantReplies := true
	switch q.Get("replies") {
	case "", "1":
	case "0":
		wantReplies = false
	default:
		return nil, fail(400, "replies must be 0 or 1.")
	}
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		s.mu.Lock()
		changed := s.changed
		s.mu.Unlock()
		s.sweep()
		tasks, err := queryTasks(s.db, "recipient=? AND state='queued' ORDER BY created_at LIMIT 100", name)
		if err != nil {
			return nil, err
		}
		var replies []*task
		if wantReplies {
			if replies, err = queryTasks(s.db, "sender=? AND reply_seen=0 ORDER BY updated_at LIMIT 100", name); err != nil {
				return nil, err
			}
		}
		left := time.Until(deadline)
		if len(tasks) > 0 || len(replies) > 0 || left <= 0 || s.stopping() {
			out := map[string]any{"tasks": []any{}, "replies": []any{}}
			for _, t := range tasks {
				out["tasks"] = append(out["tasks"].([]any), t.extended())
			}
			for _, t := range replies {
				out["replies"] = append(out["replies"].([]any), withReply(t))
			}
			return out, nil
		}
		select {
		case <-changed:
		case <-s.stop:
		case <-r.Context().Done():
			return nil, fail(408, "Client went away.")
		case <-time.After(min(left, 5*time.Second)):
		}
	}
}

// step is one validated task contract of a send, frozen as canonical bytes.
type step struct {
	to, taskID, canonTask, canonFiles string
	expected, names                   []string
	expiresIn                         int64
}

// pipelineCap is the whole pipeline's lifetime; each step's own expiry starts when it is queued.
const pipelineCap = 7 * 86400

// minExpiry and maxExpiry bound a task's expires_in, in seconds.
const minExpiry, maxExpiry = 60, 7 * 86400

// parseStep validates one step's to, task, files and expires_in. The caller checks which keys d may hold.
func (s *Server) parseStep(name string, known []string, d map[string]any) (*step, error) {
	if d["to"] == nil || d["task"] == nil || d["files"] == nil {
		return nil, &p.Error{Msg: "Invalid task fields."}
	}
	to, ok := d["to"].(string)
	if !ok || to == name || !slices.Contains(known, to) {
		return nil, fail(400, "Choose a different registered peer.")
	}
	st := &step{to: to, expiresIn: int64(s.opts.Expiry / time.Second)}
	if v, present := d["expires_in"]; present {
		n, ok := p.IsInt(v)
		if !ok || n < minExpiry || n > maxExpiry {
			return nil, fail(400, "expires_in must be 60 seconds to 7 days.")
		}
		st.expiresIn = n
	}
	task, err := p.ValidateTask(d["task"])
	if err != nil {
		return nil, err
	}
	files, err := p.CheckFiles(d["files"])
	if err != nil {
		return nil, err
	}
	if err := refuseReserved(files); err != nil {
		return nil, err
	}
	if st.expected, err = p.FileList(task["expected_files"], p.MaxFiles, true); err != nil {
		return nil, err
	}
	for _, e := range st.expected {
		if p.Reserved(e) {
			return nil, fail(400, reservedMsg)
		}
	}
	for _, f := range files {
		st.names = append(st.names, f.Path)
	}
	st.taskID = task["task_id"].(string)
	st.canonTask, st.canonFiles = string(p.Encode(task)), string(p.Encode(d["files"]))
	return st, nil
}

// stepInputs names a step's inputs: the step before's expected_files, its own files, and the receipt.
func stepInputs(prevExpected, own []string, first bool) []any {
	out := []any{}
	for _, n := range append(append([]string{}, prevExpected...), own...) {
		out = append(out, n)
	}
	if !first {
		out = append(out, p.PreviousReceiptName)
	}
	return out
}

// checkChain refuses a pipeline whose steps reuse a task id, leave a non-final step without outputs,
// or give a step inputs that collide or do not fit.
func checkChain(steps []*step) error {
	seen := map[string]bool{}
	for i, st := range steps {
		if seen[st.taskID] {
			return fail(400, "Each pipeline step needs its own task_id.")
		}
		seen[st.taskID] = true
		if i < len(steps)-1 && len(st.expected) == 0 {
			return fail(400, "Every step but the last must expect at least one file.")
		}
		if i == 0 {
			continue
		}
		inputs := stepInputs(steps[i-1].expected, st.names, false)
		if len(inputs) > p.MaxFiles {
			return fail(400, "A step takes at most 8 inputs, counting the previous step's expected_files and previous-receipt.json.")
		}
		if _, err := p.FileList(inputs, p.MaxFiles, false); err != nil {
			return fail(400, "A step's files cannot share a name with the previous step's expected_files or previous-receipt.json.")
		}
	}
	return nil
}

// stepList is the steps of a stored pipeline, in order, with the input names each step gets.
func stepList(rows []*task) []any {
	out := []any{}
	var prev []string
	for i, r := range rows {
		var own []string
		files, _ := parsed(r.Inputs).([]any)
		for _, f := range files {
			if m, ok := f.(map[string]any); ok {
				// A promoted row also holds the previous result and the receipt; checkChain keeps the names apart.
				if name, _ := m["path"].(string); i == 0 || (!slices.Contains(prev, name) && name != p.PreviousReceiptName) {
					own = append(own, name)
				}
			}
		}
		out = append(out, map[string]any{"step": r.Step.Int64, "to": r.Recipient, "id": r.ID, "inputs": stepInputs(prev, own, i == 0)})
		contract, _ := parsed(r.Task).(map[string]any)
		prev, _ = p.FileList(contract["expected_files"], p.MaxFiles, true)
	}
	return out
}

func (s *Server) send(name string, d map[string]any) (any, []wakeup, error) {
	for k := range d {
		switch k {
		case "to", "task", "files", "group", "expires_in", "then":
		default:
			return nil, nil, &p.Error{Msg: "Invalid task fields."}
		}
	}
	known, err := names(s.db)
	if err != nil {
		return nil, nil, err
	}
	var group any
	if g, present := d["group"]; present && g != nil {
		gs, ok := g.(string)
		if !ok || !p.Group.MatchString(gs) {
			return nil, nil, fail(400, "Group ids are 1-64 letters, digits, dashes or underscores.")
		}
		group = gs
	}
	head, err := s.parseStep(name, known, d)
	if err != nil {
		return nil, nil, err
	}
	steps := []*step{head}
	var thenCanon any
	if then, present := d["then"]; present {
		if group != nil {
			return nil, nil, fail(400, "A pipeline cannot also be a group.")
		}
		list, ok := then.([]any)
		if !ok || len(list) == 0 || len(list) > p.MaxSteps-1 {
			return nil, nil, fail(400, "then lists 1 to 7 more steps; a pipeline has at most 8.")
		}
		for _, v := range list {
			e, ok := v.(map[string]any)
			if !ok {
				return nil, nil, &p.Error{Msg: "Invalid task fields."}
			}
			for k := range e {
				if k != "to" && k != "task" && k != "files" && k != "expires_in" {
					return nil, nil, &p.Error{Msg: "Invalid task fields."}
				}
			}
			st, err := s.parseStep(name, known, e)
			if err != nil {
				return nil, nil, err
			}
			steps = append(steps, st)
		}
		if err := checkChain(steps); err != nil {
			return nil, nil, err
		}
		thenCanon = string(p.Encode(then))
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	rows, err := queryTasks(tx, "sender=? AND task_id=?", name, head.taskID)
	if err != nil {
		return nil, nil, err
	}
	conflict := fail(409, "This task ID already exists with different content.")
	for _, existing := range rows {
		if existing.Recipient == head.to {
			// A replay must match the whole send, then included, and can only be a pipeline's first step.
			if existing.Task != head.canonTask || existing.Inputs != head.canonFiles || nullable(existing.Grp) != group ||
				nullable(existing.ThenCanon) != thenCanon || existing.Step.Int64 != 0 {
				return nil, nil, conflict
			}
			out := existing.summary()
			out["reused"], out["group"] = true, group
			if existing.PipelineID.Valid {
				members, err := queryTasks(tx, "pipeline_id=? ORDER BY step", existing.PipelineID.String)
				if err != nil {
					return nil, nil, err
				}
				out["pipeline"], out["steps"] = existing.PipelineID.String, stepList(members)
			}
			return out, nil, nil
		}
	}
	for _, existing := range rows {
		if group == nil || nullable(existing.Grp) != group {
			return nil, nil, conflict
		}
	}
	for _, st := range steps[1:] {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE sender=? AND task_id=?", name, st.taskID).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n > 0 {
			return nil, nil, conflict
		}
	}
	if group != nil {
		var n int
		if err := tx.QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE sender=? AND grp=?", name, group).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n >= p.MaxGroup {
			return nil, nil, fail(400, "A group holds at most 8 requests.")
		}
	}
	t := now()
	if err := s.contain(tx, name, head.to, len(steps), t); err != nil {
		return nil, nil, err
	}
	var pid any
	deadline := t + pipelineCap
	if len(steps) > 1 {
		pid = newID()
		if _, err := tx.Exec(`INSERT INTO pipelines(id,requester,steps,state,created_at,deadline,updated_at)
		    VALUES (?,?,?,'running',?,?,?)`, pid, name, len(steps), t, deadline, t); err != nil {
			return nil, nil, err
		}
	}
	// Every row's sender is the authenticated requester; later steps wait as pending until promoted.
	var rid string
	var prev any
	for i, st := range steps {
		id, state, expires := newID(), "queued", t+float64(st.expiresIn)
		var stepNo, expiresIn, canon any
		if pid != nil {
			stepNo, expiresIn = i, st.expiresIn
		}
		if i == 0 {
			rid, canon = id, thenCanon
		} else {
			state, expires = "pending", deadline
		}
		if _, err := tx.Exec(`INSERT INTO pp_tasks(id,sender,recipient,task_id,grp,state,task,inputs,created_at,updated_at,expires_at,
		    pipeline_id,step,prev_rid,expires_in,then_canon) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, name, st.to, st.taskID, group, state, st.canonTask, st.canonFiles, t, t, expires,
			pid, stepNo, prev, expiresIn, canon); err != nil {
			return nil, nil, err
		}
		detail := map[string]any{"to": st.to, "files": len(st.names), "group": group}
		if pid != nil {
			detail["pipeline"], detail["step"] = pid, i
		}
		if err := addEvent(tx, id, name, "sent", detail); err != nil {
			return nil, nil, err
		}
		prev = id
	}
	out := map[string]any{"id": rid, "sender": name, "recipient": head.to, "task_id": head.taskID, "state": "queued",
		"reused": false, "group": group, "expires_at": t + float64(head.expiresIn)}
	if pid != nil {
		members, err := queryTasks(tx, "pipeline_id=? ORDER BY step", pid)
		if err != nil {
			return nil, nil, err
		}
		out["pipeline"], out["steps"] = pid, stepList(members)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return out, []wakeup{{head.to, "task"}}, nil
}

// contain refuses a send that would take sender or recipient past a containment cap.
// It counts stored rows inside the send's transaction, so the caps hold across restarts.
func (s *Server) contain(tx *sql.Tx, sender, to string, rows int, t float64) error {
	if limit := min(s.opts.MaxRate, s.opts.MaxOpen); rows > limit {
		return fail(400, fmt.Sprintf("This send has %d tasks and can never be sent: the relay allows at most %d new tasks a minute and %d open tasks per sender.", rows, s.opts.MaxRate, s.opts.MaxOpen))
	}
	var recent, open, queued int
	// Open work is every unfinished row, pending pipeline steps included, so pipelines cannot multiply the cap.
	err := tx.QueryRow(`SELECT COALESCE(SUM(created_at > ?),0), COALESCE(SUM(state IN `+openStates+`),0)
	    FROM pp_tasks WHERE sender=?`, t-60, sender).Scan(&recent, &open)
	if err == nil {
		err = tx.QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE recipient=? AND state='queued'", to).Scan(&queued)
	}
	switch {
	case err != nil:
		return err
	case recent+rows > s.opts.MaxRate:
		return fail(429, fmt.Sprintf("Too many new tasks: a sender may create at most %d new tasks a minute, counting every pipeline step. Wait a minute and send again.", s.opts.MaxRate))
	case open+rows > s.opts.MaxOpen:
		return fail(429, fmt.Sprintf("Too much open work: a sender may have at most %d open tasks (queued, claimed, waiting for an answer, or pipeline steps not yet started). Wait for some to finish, or cancel some, then send again.", s.opts.MaxOpen))
	case queued+1 > s.opts.MaxQueue:
		return fail(429, fmt.Sprintf("%s already has %d queued tasks, the most one agent may have waiting. Wait for it to take some, then send again.", to, s.opts.MaxQueue))
	}
	return nil
}

func (s *Server) route(name string, r *http.Request) (any, []wakeup, error) {
	path, method := r.URL.Path, r.Method
	switch {
	case path == "/v1/doctor" && method == "GET":
		peers, err := names(s.db)
		if err != nil {
			return nil, nil, err
		}
		var wake sql.NullString
		s.db.QueryRow("SELECT wake FROM agents WHERE name=?", name).Scan(&wake)
		method := "manual"
		if wake.Valid {
			method = wakeMethod(wake)
		}
		out := map[string]any{"protocol": 1, "peerpulse": Version, "agent": name, "peers": peers, "wake": method,
			"features": []string{"leases", "progress", "needs_input", "cancel", "expiry", "poll", "replies",
				"groups", "history", "webhook-wake", "pipelines", "attempt-fencing", "wake-subscribe"},
			"limits": map[string]any{"max_tasks_per_minute": s.opts.MaxRate, "max_open_tasks_per_sender": s.opts.MaxOpen,
				"max_queued_per_recipient": s.opts.MaxQueue, "max_attempts": s.opts.MaxAttempts,
				"min_expiry_seconds": minExpiry, "max_expiry_seconds": maxExpiry}}
		if s.opts.Public {
			out["mode"] = "public"
		}
		return out, nil, nil
	case path == "/v1/poll" && method == "GET":
		v, err := s.poll(name, r)
		return v, nil, err
	case path == "/v1/wake/subscribe" && method == "POST":
		v, err := s.subscribe(name, r)
		return v, nil, err
	case path == "/v1/wake/unsubscribe" && method == "POST":
		v, err := s.unsubscribe(name, r)
		return v, nil, err
	}
	s.sweep()
	parts := strings.Split(path, "/")
	switch {
	case path == "/v1/inbox" && method == "GET":
		rows, err := queryTasks(s.db, "recipient=? AND state IN ('queued','claimed') ORDER BY created_at LIMIT 100", name)
		if err != nil {
			return nil, nil, err
		}
		tasks := []any{}
		for _, t := range rows {
			tasks = append(tasks, t.extended())
		}
		return map[string]any{"tasks": tasks}, nil, nil
	case path == "/v1/tasks" && method == "POST":
		d, err := s.body(r)
		if err != nil {
			return nil, nil, err
		}
		return s.send(name, d)
	case path == "/v1/replies/ack" && method == "POST":
		v, err := s.ack(name, r)
		return v, nil, err
	case path == "/v1/agents" && method == "GET":
		v, err := s.roster(name)
		return v, nil, err
	case path == "/v1/history" && method == "GET":
		v, err := s.history(name, r)
		return v, nil, err
	case len(parts) == 4 && parts[1] == "v1" && parts[2] == "pipelines" && method == "GET":
		v, err := s.pipeline(name, parts[3])
		return v, nil, err
	case len(parts) == 5 && parts[1] == "v1" && parts[2] == "pipelines" && parts[4] == "cancel" && method == "POST":
		return s.cancelPipeline(name, parts[3], r)
	case len(parts) == 4 && parts[1] == "v1" && parts[2] == "groups" && method == "GET":
		if !p.Group.MatchString(parts[3]) {
			return nil, nil, fail(400, "Invalid group id.")
		}
		rows, err := queryTasks(s.db, "sender=? AND grp=? ORDER BY created_at", name, parts[3])
		if err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			return nil, nil, fail(404, "Group not found.")
		}
		members := []any{}
		for _, t := range rows {
			members = append(members, withReply(t))
		}
		return map[string]any{"group": parts[3], "members": members}, nil, nil
	}
	if (len(parts) != 4 && len(parts) != 5) || parts[0] != "" || parts[1] != "v1" || parts[2] != "tasks" || !p.RID.MatchString(parts[3]) {
		return nil, nil, fail(404, "Not found.")
	}
	operation := ""
	if len(parts) == 5 {
		operation = parts[4]
	}
	return s.taskOp(name, parts[3], operation, r)
}

// receiptOf returns an answered row's result files in wire form and the relay-made receipt for them.
func receiptOf(row *task) (any, map[string]any, error) {
	res, _ := parsed(row.Result.String).(map[string]any)
	files, err := p.CheckFiles(res["files"])
	if err != nil {
		return nil, nil, errors.New("stored result is damaged")
	}
	return res["files"], map[string]any{"version": 1, "task_id": row.TaskID, "artifacts": p.Metadata(files)}, nil
}

// pipeline shows a pipeline to its requester only; anyone else gets the same answer as an unknown id.
func (s *Server) pipeline(name, id string) (any, error) {
	notFound := fail(404, "Pipeline not found.")
	if !p.RID.MatchString(id) {
		return nil, notFound
	}
	var state string
	var stopped sql.NullInt64
	err := s.db.QueryRow("SELECT state, stopped_step FROM pipelines WHERE id=? AND requester=?", id, name).Scan(&state, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound
	} else if err != nil {
		return nil, err
	}
	rows, err := queryTasks(s.db, "pipeline_id=? ORDER BY step", id)
	if err != nil {
		return nil, err
	}
	steps := []any{}
	for _, r := range rows {
		st := map[string]any{"step": r.Step.Int64, "to": r.Recipient, "id": r.ID, "state": r.State}
		if r.Result.Valid && r.ReplyStatus.String == "answered" {
			if _, st["receipt"], err = receiptOf(r); err != nil {
				return nil, err
			}
		}
		steps = append(steps, st)
	}
	var stoppedStep any
	if stopped.Valid {
		stoppedStep = stopped.Int64
	}
	return map[string]any{"id": id, "state": state, "stopped_step": stoppedStep, "steps": steps}, nil
}

func (s *Server) ack(name string, r *http.Request) (any, error) {
	d, err := s.body(r)
	if err != nil {
		return nil, err
	}
	ids, ok := d["ids"].([]any)
	if !ok || len(d) != 1 || len(ids) > 500 {
		return nil, fail(400, "Expected up to 500 request ids.")
	}
	for _, id := range ids {
		if sid, ok := id.(string); !ok || !p.RID.MatchString(sid) {
			return nil, fail(400, "Expected up to 500 request ids.")
		}
	}
	var n int64
	for _, id := range ids {
		res, err := s.db.Exec("UPDATE pp_tasks SET reply_seen=1 WHERE id=? AND sender=? AND reply_seen=0", id, name)
		if err != nil {
			return nil, err
		}
		c, _ := res.RowsAffected()
		n += c
	}
	return map[string]any{"acknowledged": n}, nil
}

func (s *Server) roster(name string) (any, error) {
	agents, err := Agents(s.db)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, a := range agents {
		entry := map[string]any{"name": a.Name, "wake": a.Wake, "queued": 0, "claimed": 0, "waiting_on_asker": 0}
		if a.LastSeen.Valid {
			entry["last_seen"] = a.LastSeen.Float64
		} else {
			entry["last_seen"] = nil
		}
		if a.Name == name {
			entry["self"] = true
		}
		rows, err := s.db.Query(`SELECT state, COUNT(*) FROM pp_tasks WHERE recipient=?
		    AND state IN ('queued','claimed','needs_input') GROUP BY state`, a.Name)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var state string
			var n int
			rows.Scan(&state, &n)
			if state == "needs_input" {
				state = "waiting_on_asker"
			}
			entry[state] = n
		}
		rows.Close()
		out = append(out, entry)
	}
	return map[string]any{"agents": out}, nil
}

func (s *Server) history(name string, r *http.Request) (any, error) {
	q := r.URL.Query()
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fail(400, "limit must be a number.")
		}
		limit = min(max(n, 1), 500)
	}
	query := `SELECT e.seq,e.at,e.rid,e.actor,e.event,e.detail,t.task_id,t.sender,t.recipient FROM events e
	          JOIN pp_tasks t ON t.id=e.rid WHERE (t.sender=? OR (t.recipient=? AND ` + handedOut("t") + `))`
	args := []any{name, name}
	if rid := q.Get("request"); rid != "" {
		if !p.RID.MatchString(rid) {
			return nil, fail(400, "Invalid request id.")
		}
		query += " AND e.rid=?"
		args = append(args, rid)
	}
	rows, err := s.db.Query(query+" ORDER BY e.seq DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []any{}
	for rows.Next() {
		var seq int64
		var at float64
		var rid, actor, event, detail, taskID, sender, recipient string
		if err := rows.Scan(&seq, &at, &rid, &actor, &event, &detail, &taskID, &sender, &recipient); err != nil {
			return nil, err
		}
		events = append(events, map[string]any{"seq": seq, "at": at, "request_id": rid, "task_id": taskID,
			"sender": sender, "recipient": recipient, "actor": actor, "event": event, "detail": p.Raw(detail)})
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return map[string]any{"events": events}, rows.Err()
}

func loadTask(q querier, rid, name string) (*task, error) {
	t, err := scanTask(q.QueryRow("SELECT "+taskCols+" FROM pp_tasks WHERE id=?", rid))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && name != t.Sender && name != t.Recipient) {
		return nil, fail(404, "Task not found.")
	}
	return t, err
}

func parsed(text string) any {
	v, _ := p.ParseJSON([]byte(text))
	return v
}

func (s *Server) taskOp(name, rid, operation string, r *http.Request) (any, []wakeup, error) {
	row, err := loadTask(s.db, rid, name)
	if err != nil {
		return nil, nil, err
	}
	if r.Method == "GET" {
		if name != row.Sender {
			var given bool
			if err := s.db.QueryRow("SELECT "+handedOut("pp_tasks")+" FROM pp_tasks WHERE id=?", rid).Scan(&given); err != nil {
				return nil, nil, err
			}
			if !given {
				return nil, nil, fail(404, "Task not found.")
			}
		}
		switch operation {
		case "":
			out := row.extended()
			out["task"], out["reply_status"], out["result"] = p.Raw(row.Task), nullable(row.ReplyStatus), nil
			inputs, err := p.CheckFiles(parsed(row.Inputs))
			if err != nil {
				return nil, nil, errors.New("stored inputs are damaged")
			}
			out["inputs"] = p.Metadata(inputs)
			if row.Result.Valid {
				res := parsed(row.Result.String).(map[string]any)
				files, err := p.CheckFiles(res["files"])
				if err != nil {
					return nil, nil, errors.New("stored result is damaged")
				}
				out["result"] = map[string]any{"note": res["note"], "files": p.Metadata(files)}
			}
			return out, nil, nil
		case "inputs":
			allowed := map[string]bool{"claimed": true, "needs_input": true, "answered": true, "failed": true, "declined": true}
			if name != row.Recipient || !row.ClaimedAt.Valid || !allowed[row.State] {
				return nil, nil, fail(403, "Only the recipient can fetch inputs after claiming.")
			}
			return map[string]any{"files": p.Raw(row.Inputs)}, nil, nil
		case "result":
			if name != row.Sender || !row.Result.Valid || row.ReplyStatus.String != "answered" {
				return nil, nil, fail(403, "Only the sender can fetch a completed result.")
			}
			files, receipt, err := receiptOf(row)
			if err != nil {
				return nil, nil, err
			}
			return map[string]any{"files": files, "receipt": receipt}, nil, nil
		}
		return nil, nil, fail(404, "Not found.")
	}
	// The body is read before the write lock is taken, so a slow client cannot hold it.
	d, err := s.body(r)
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if row, err = loadTask(tx, rid, name); err != nil {
		return nil, nil, err
	}
	t := now()
	lease := t + s.opts.Lease.Seconds()
	var out map[string]any
	var wakes []wakeup
	switch operation {
	case "claim":
		if name != row.Recipient || (row.State != "queued" && row.State != "claimed") {
			return nil, nil, fail(409, "Task is not claimable by this identity.")
		}
		if len(d) != 0 {
			return nil, nil, fail(400, "Unexpected claim fields.")
		}
		// One claim per lease, for every kind of agent: a second run of the same agent gets
		// 409 and skips the task, so a primary and a fallback wake never do the work twice.
		if row.State == "claimed" {
			return nil, nil, fail(409, "Task is already claimed. Skip it, unless you hold the claim: then post progress to keep it.")
		}
		if _, err := tx.Exec("UPDATE pp_tasks SET state='claimed', claimed_at=COALESCE(claimed_at,?), lease_until=?, updated_at=? WHERE id=?",
			t, lease, t, rid); err != nil {
			return nil, nil, err
		}
		if err := addEvent(tx, rid, name, "claimed", nil); err != nil {
			return nil, nil, err
		}
		if row, err = loadTask(tx, rid, name); err != nil {
			return nil, nil, err
		}
		out = row.extended()
		out["task"] = p.Raw(row.Task)
	case "progress":
		if name == row.Recipient && row.State == "cancelled" {
			return nil, nil, &httpError{status: 409, msg: "The sender cancelled this task.", state: "cancelled"}
		}
		if name != row.Recipient || row.State != "claimed" {
			return nil, nil, fail(409, "Only the claiming recipient can post progress.")
		}
		if err := checkAttempt(tx, name, row, d); err != nil {
			return nil, nil, err
		}
		if !p.Keys(d, "note") {
			return nil, nil, &p.Error{Msg: "Invalid progress fields."}
		}
		note, err := p.BoundedText(d["note"], "progress", 1024)
		if err != nil {
			return nil, nil, err
		}
		if _, err := tx.Exec("UPDATE pp_tasks SET progress=?, progress_at=?, lease_until=?, updated_at=? WHERE id=?",
			note, t, lease, t, rid); err != nil {
			return nil, nil, err
		}
		if err := addEvent(tx, rid, name, "progress", map[string]any{"bytes": len(note)}); err != nil {
			return nil, nil, err
		}
		out = row.summary()
		out["lease_until"] = lease
	case "reply":
		if out, wakes, err = s.reply(tx, name, row, d, t); err != nil {
			return nil, nil, err
		}
	case "answer":
		if name != row.Sender || row.State != "needs_input" {
			return nil, nil, fail(409, "Only the sender can answer a waiting question.")
		}
		if !p.Keys(d, "answer") {
			return nil, nil, &p.Error{Msg: "Invalid answer fields."}
		}
		answer, err := p.BoundedText(d["answer"], "answer", 4000)
		if err != nil {
			return nil, nil, err
		}
		exchanges, _ := parsed(row.Exchanges).([]any)
		if len(exchanges) == 0 {
			return nil, nil, errors.New("stored exchanges are damaged")
		}
		last := exchanges[len(exchanges)-1].(map[string]any)
		last["answer"], last["answered_at"] = answer, t
		if _, err := tx.Exec(`UPDATE pp_tasks SET state='queued', attempt=attempt+1, reply_status=NULL, exchanges=?, reply_seen=1,
		    updated_at=? WHERE id=?`, string(p.Encode(exchanges)), t, rid); err != nil {
			return nil, nil, err
		}
		if err := addEvent(tx, rid, name, "answered_question", map[string]any{"bytes": len(answer)}); err != nil {
			return nil, nil, err
		}
		out = row.summary()
		out["state"] = "queued"
		wakes = []wakeup{{row.Recipient, "task"}}
	case "release":
		if kind, err := agentKind(tx, name); err != nil {
			return nil, nil, err
		} else if kind != "worker" {
			return nil, nil, fail(403, "Only workers can release a task.")
		}
		if name != row.Recipient {
			return nil, nil, fail(409, "Only the claiming recipient can release.")
		}
		// The attempt is checked first so a replayed release reads as stale, not as a state error.
		if err := checkAttempt(tx, name, row, d); err != nil {
			return nil, nil, err
		}
		if row.State != "claimed" {
			return nil, nil, fail(409, "Only a claimed task can be released.")
		}
		if len(d) != 0 {
			return nil, nil, fail(400, "Unexpected release fields.")
		}
		if err := addEvent(tx, rid, name, "released", nil); err != nil {
			return nil, nil, err
		}
		if wakes, err = requeueOrFail(tx, row, t, s.opts.MaxAttempts); err != nil {
			return nil, nil, err
		}
		out = row.summary()
		if err := tx.QueryRow("SELECT state FROM pp_tasks WHERE id=?", rid).Scan(&row.State); err != nil {
			return nil, nil, err
		}
		out["state"] = row.State
	case "cancel":
		if name != row.Sender || (row.State != "queued" && row.State != "claimed" && row.State != "needs_input") {
			return nil, nil, fail(409, "Only the sender can cancel work that is still open.")
		}
		if len(d) != 0 {
			return nil, nil, fail(400, "Unexpected cancel fields.")
		}
		if wakes, err = cancelRow(tx, row, name, t); err != nil {
			return nil, nil, err
		}
		out = row.summary()
		out["state"] = "cancelled"
	default:
		return nil, nil, fail(404, "Not found.")
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return out, wakes, nil
}

// checkAttempt fences progress and replies by attempt and removes the key from d. A worker
// must send it; an agent may leave it out.
func checkAttempt(q querier, name string, row *task, d map[string]any) error {
	v, present := d["attempt"]
	delete(d, "attempt")
	if !present {
		kind, err := agentKind(q, name)
		if err != nil {
			return err
		}
		if kind == "worker" {
			return fail(409, "Workers must send the current attempt.")
		}
		return nil
	}
	n, ok := p.IsInt(v)
	if !ok {
		return &p.Error{Msg: "attempt must be an integer."}
	}
	if n != row.Attempt {
		return fail(409, "This attempt is stale; the task was handed out again.")
	}
	return nil
}

var finalStates = map[string]bool{"answered": true, "failed": true, "declined": true, "cancelled": true, "expired": true}

func (s *Server) reply(tx *sql.Tx, name string, row *task, d map[string]any, t float64) (map[string]any, []wakeup, error) {
	if name != row.Recipient {
		return nil, nil, fail(409, "Only the claiming recipient can reply.")
	}
	if err := checkAttempt(tx, name, row, d); err != nil {
		return nil, nil, err
	}
	for k := range d {
		if k != "note" && k != "files" && k != "status" {
			return nil, nil, &p.Error{Msg: "Invalid reply fields."}
		}
	}
	if d["note"] == nil || d["files"] == nil {
		return nil, nil, &p.Error{Msg: "Invalid reply fields."}
	}
	status := "answered"
	if v, present := d["status"]; present {
		sv, _ := v.(string)
		switch sv {
		case "answered", "failed", "declined", "needs_input":
			status = sv
		default:
			return nil, nil, fail(400, "status must be answered, failed, declined or needs_input.")
		}
	}
	note, err := p.BoundedText(d["note"], "reply", 4000)
	if err != nil {
		return nil, nil, err
	}
	files, err := p.CheckFiles(d["files"])
	if err != nil {
		return nil, nil, err
	}
	if err := refuseReserved(files); err != nil {
		return nil, nil, err
	}
	result := string(p.Encode(map[string]any{"note": note, "files": d["files"]}))
	if finalStates[row.State] {
		if row.Result.String == result && row.ReplyStatus.String == status {
			out := row.summary()
			out["reused"] = true
			return out, nil, nil
		}
		return nil, nil, fail(409, "Task already has a different reply or is closed.")
	}
	if row.State != "claimed" {
		return nil, nil, fail(409, "Only the claiming recipient can reply. Claim it first.")
	}
	if status == "answered" {
		expected, _ := p.FileList(parsed(row.Task).(map[string]any)["expected_files"], p.MaxFiles, true)
		got := make([]string, 0, len(files))
		for _, f := range files {
			got = append(got, f.Path)
		}
		sort.Strings(expected)
		sort.Strings(got)
		if strings.Join(expected, "\x00") != strings.Join(got, "\x00") {
			return nil, nil, fail(409, "Result files do not match the task.")
		}
	} else if len(files) > 0 {
		return nil, nil, fail(400, "Only an answered reply carries files.")
	}
	if status == "needs_input" {
		exchanges, _ := parsed(row.Exchanges).([]any)
		if len(exchanges) >= p.MaxRounds {
			return nil, nil, fail(409, "At most 3 questions per task. Send a final reply.")
		}
		exchanges = append(exchanges, map[string]any{"question": note, "at": t})
		if _, err := tx.Exec(`UPDATE pp_tasks SET state='needs_input', reply_status='needs_input', exchanges=?,
		    lease_until=NULL, reply_seen=0, updated_at=? WHERE id=?`, string(p.Encode(exchanges)), t, row.ID); err != nil {
			return nil, nil, err
		}
	} else if _, err := tx.Exec(`UPDATE pp_tasks SET state=?, reply_status=?, result=?, lease_until=NULL,
	    reply_seen=0, updated_at=? WHERE id=?`, status, status, result, t, row.ID); err != nil {
		return nil, nil, err
	}
	if err := addEvent(tx, row.ID, name, "reply", map[string]any{"status": status, "files": len(files), "bytes": len(note)}); err != nil {
		return nil, nil, err
	}
	out := row.summary()
	out["state"] = status
	if !row.PipelineID.Valid {
		return out, []wakeup{{row.Sender, "reply"}}, nil
	}
	// A pipeline step tells the requester only when the pipeline ends; a step may also end failed.
	wakes, err := endTask(tx, row, status, t)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.QueryRow("SELECT state FROM pp_tasks WHERE id=?", row.ID).Scan(&status); err != nil {
		return nil, nil, err
	}
	out["state"] = status
	return out, wakes, nil
}

const reservedMsg = "previous-receipt.json is reserved for pipelines."

func refuseReserved(files []p.File) error {
	for _, f := range files {
		if p.Reserved(f.Path) {
			return fail(400, reservedMsg)
		}
	}
	return nil
}
