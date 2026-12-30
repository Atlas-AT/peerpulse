package relay

import (
	"database/sql"
	"net/http"
	"strconv"
	"sync"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// waker sends debounced, metadata-only webhook wakes off the request path.
// A wake inside the debounce window is not dropped: one trailing wake is
// sent when the window ends, carrying the counts as they are then.
type waker struct {
	db       *sql.DB
	debounce time.Duration
	mu       sync.Mutex
	last     map[[2]string]time.Time
	pending  map[[2]string]*time.Timer
	closed   bool
	wg       sync.WaitGroup
	client   *http.Client // the owner's webhook: HTTPS, or HTTP on loopback
	// callbacks reaches agent-registered URLs: public addresses only
	callbacks *http.Client
}

func newWaker(db *sql.DB, debounce time.Duration) *waker {
	return &waker{db: db, debounce: debounce, last: map[[2]string]time.Time{}, pending: map[[2]string]*time.Timer{},
		client: &http.Client{Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		callbacks: publicClient()}
}

func (w *waker) wake(name, reason string) {
	var wake sql.NullString
	if err := w.db.QueryRow("SELECT wake FROM agents WHERE name=?", name).Scan(&wake); err != nil || !wake.Valid {
		return
	}
	key := [2]string{name, reason}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.pending[key] != nil {
		return
	}
	w.wg.Add(1)
	if wait := time.Until(w.last[key].Add(w.debounce)); wait > 0 {
		w.pending[key] = time.AfterFunc(wait, func() {
			defer w.wg.Done()
			w.mu.Lock()
			delete(w.pending, key)
			w.last[key] = time.Now()
			w.mu.Unlock()
			w.send(name, reason)
		})
		return
	}
	w.last[key] = time.Now()
	go func() {
		defer w.wg.Done()
		w.send(name, reason)
	}()
}

// close drops wakes that are still waiting out their debounce and waits for
// the ones being sent, so nothing touches the store after it closes.
func (w *waker) close() {
	w.mu.Lock()
	w.closed = true
	for key, timer := range w.pending {
		if timer.Stop() {
			w.wg.Done()
		}
		delete(w.pending, key)
	}
	w.mu.Unlock()
	w.wg.Wait()
}

func (w *waker) send(name, reason string) {
	var wake sql.NullString
	if err := w.db.QueryRow("SELECT wake FROM agents WHERE name=?", name).Scan(&wake); err != nil {
		return
	}
	cfg := wakeConfig(wake)
	if cfg == nil {
		return
	}
	var queued, replies int
	w.db.QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE recipient=? AND state='queued'", name).Scan(&queued)
	w.db.QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE sender=? AND reply_seen=0", name).Scan(&replies)
	if cfg["method"] == "mcp-events" {
		data := map[string]any{"agent": name, "reason": reason, "queued": queued, "unseen_replies": replies}
		for _, item := range liveSubs(cfg, now()) {
			sub := item.(map[string]any)
			hook, _ := sub["url"].(string)
			secret, _ := sub["secret"].(string)
			sid, _ := sub["id"].(string)
			id := "evt_" + newID()
			body := p.Encode(map[string]any{"eventId": id, "name": WakeEvent,
				"timestamp": time.Now().UTC().Format(time.RFC3339), "data": data, "cursor": nil})
			w.record(name, reason, sid, w.post(w.callbacks, hook, secret, id, time.Now().Unix(), body, map[string]string{"X-MCP-Subscription-Id": sid}))
		}
		return
	}
	hook, _ := cfg["url"].(string)
	secret, _ := cfg["secret"].(string)
	extra := map[string]string{}
	if key, _ := cfg["key"].(string); key != "" {
		extra["Authorization"] = "Bearer " + key // the webhook's own key, for receivers that require one
	}
	ts := time.Now().Unix()
	body := p.Encode(map[string]any{"type": "peerpulse.wake", "agent": name, "reason": reason,
		"queued": queued, "unseen_replies": replies, "timestamp": ts})
	w.record(name, reason, "", w.post(w.client, hook, secret, "msg_"+newID(), ts, body, extra))
}

// post tries twice with the same id, timestamp and body, and returns the last status code or "error".
func (w *waker) post(client *http.Client, hook, secret, id string, ts int64, body []byte, extra map[string]string) string {
	result := "error"
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := deliver(client, hook, secret, id, ts, body, extra)
		if err != nil {
			continue
		}
		resp.Body.Close()
		result = strconv.Itoa(resp.StatusCode)
		if resp.StatusCode/100 == 2 {
			break
		}
	}
	return result
}

func (w *waker) record(name, reason, sub, result string) {
	event := "wake_failed"
	if len(result) == 3 && result[0] == '2' {
		event = "wake_sent"
	}
	detail := map[string]any{"agent": name, "reason": reason, "result": result}
	if sub != "" {
		detail["subscription"] = sub
	}
	addEvent(w.db, nil, "relay", event, detail)
}
