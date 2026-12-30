package cli

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// The outbox keeps state-changing calls made while the relay is unreachable
// and delivers them, oldest first, on the next call that reaches it.

const exitQueued exitCode = 3

const (
	outboxMaxAge   = 7 * 24 * time.Hour
	outboxAbandon  = 2 * time.Minute
	outboxDeadline = 60 * time.Second
)

// queuedPaths are the state-changing task endpoints; claim, progress and release are not: a stale one could renew or free a lease that is no longer yours.
var queuedPaths = regexp.MustCompile(`^/v1/tasks/[^/]+/(reply|answer|cancel)$`)

func queueable(endpoint string, payload any) bool {
	return payload != nil && (endpoint == "/v1/tasks" || endpoint == "/v1/replies/ack" || queuedPaths.MatchString(endpoint))
}

// outboxDir is the outbox for one identity. It is created 0700 by enqueue, not here.
func outboxDir(id *identity) (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fail("No per-user config folder for the outbox.")
	}
	token := sha256.Sum256([]byte(id.Token))
	key := sha256.Sum256([]byte(id.URL + "\n" + hex.EncodeToString(token[:])))
	return filepath.Join(base, "peerpulse", "outbox", hex.EncodeToString(key[:])[:12]), nil
}

func enqueue(id *identity, endpoint string, payload any) error {
	dir, err := outboxDir(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	now := time.Now()
	name := strconv.FormatInt(queueStamp(now.UnixNano()), 10) + "-" + hex.EncodeToString(suffix) + ".json"
	return p.PrivateWrite(filepath.Join(dir, name), p.Encode(map[string]any{
		"endpoint": endpoint, "payload": payload, "queued_at": now.Unix()}))
}

// lastStamp keeps queue names in call order when the clock is coarse (Windows ticks in about 0.5 ms).
var lastStamp atomic.Int64

func queueStamp(n int64) int64 {
	for {
		old := lastStamp.Load()
		if n <= old {
			n = old + 1
		}
		if lastStamp.CompareAndSwap(old, n) {
			return n
		}
	}
}

// pending lists the queue files, oldest first; with sending, claim files too.
func pending(dir string, sending bool) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if n := e.Name(); strings.HasSuffix(n, ".json") || (sending && strings.HasSuffix(n, ".sending")) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func flush(id *identity, c *Client, notice io.Writer) (sent, left int) {
	dir, err := outboxDir(id)
	if err != nil {
		return 0, 0
	}
	// A claim is a NAME.sending file created only if absent, which is atomic on every system
	// (unlike rename, which replaces an existing file on Windows). A claim older than outboxAbandon
	// belongs to a flush that died; the entry is retried.
	for _, n := range pending(dir, true) {
		if base, ok := strings.CutSuffix(n, ".sending"); ok {
			lock := filepath.Join(dir, n)
			if info, err := os.Stat(lock); err == nil && time.Since(info.ModTime()) > outboxAbandon {
				if info.Size() > 0 {
					os.Rename(lock, filepath.Join(dir, base+".json")) // a claim from an older version holds the entry itself
				} else {
					os.Remove(lock)
				}
			}
		}
	}
	names := pending(dir, false)
	for i, n := range names {
		path, claimed := filepath.Join(dir, n), filepath.Join(dir, strings.TrimSuffix(n, ".json")+".sending")
		f, err := os.OpenFile(claimed, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			continue // another flush has it
		}
		f.Close()
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			os.Remove(claimed) // another flush delivered it before this one claimed it
			continue
		}
		var entry map[string]any
		if err == nil {
			v, _ := p.ParseJSON(raw)
			entry, _ = v.(map[string]any)
		}
		endpoint := text(entry["endpoint"])
		queuedAt, _ := strconv.ParseInt(fmt.Sprint(entry["queued_at"]), 10, 64)
		if endpoint == "" || entry["payload"] == nil {
			fmt.Fprintf(notice, "peerpulse: outbox: dropped unreadable entry %s.\n", n)
			os.Remove(path)
			os.Remove(claimed)
			continue
		}
		if time.Since(time.Unix(queuedAt, 0)) > outboxMaxAge {
			fmt.Fprintf(notice, "peerpulse: outbox: dropped %s queued at %s: older than 7 days.\n",
				endpoint, time.Unix(queuedAt, 0).UTC().Format(time.RFC3339))
			os.Remove(path)
			os.Remove(claimed)
			continue
		}
		v, err := c.send(id, endpoint, entry["payload"], outboxDeadline)
		var re *relayError
		if errors.Is(err, errUnreachable) || (errors.As(err, &re) && re.Status == 429) {
			os.Remove(claimed) // unreachable, or over the relay's containment cap: keep it, in order
			return sent, len(names) - i
		}
		os.Remove(path) // the relay answered; a refusal will not change on retry
		os.Remove(claimed)
		if err != nil {
			fmt.Fprintf(notice, "peerpulse: outbox: %s was refused: %s\n", endpoint, err)
			continue
		}
		rid := ""
		if m, ok := v.(map[string]any); ok && text(m["id"]) != "" {
			rid = " (request " + text(m["id"]) + ")"
		}
		fmt.Fprintf(notice, "peerpulse: outbox: delivered %s%s.\n", endpoint, rid)
		sent++
	}
	return sent, 0
}

func cmdOutbox(e *env, args []string) error {
	a, err := parseArgs(args, map[string]int{"config": flagValue}, false)
	if err != nil {
		return err
	}
	if err := a.exactly(); err != nil {
		return err
	}
	id, err := resolveIdentity(a)
	if err != nil {
		return err
	}
	dir, err := outboxDir(id)
	if err != nil {
		return err
	}
	names := pending(dir, false)
	age := 0
	if len(names) > 0 {
		if ns, err := parseQueuedNanos(names[0]); err == nil {
			age = int(time.Since(time.Unix(0, ns)).Seconds())
		}
	}
	e.emit(map[string]any{"queued": len(names), "oldest_age_seconds": age})
	return nil
}
