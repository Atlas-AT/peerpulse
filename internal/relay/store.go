// Package relay is the PeerPulse relay: a loopback HTTP server over SQLite
// that queues tasks and files between agents. It never executes task
// content, and wakes carry counts only.
package relay

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

var Version = "dev"

const schema = `
CREATE TABLE IF NOT EXISTS agents(
  name TEXT PRIMARY KEY, token_sha256 TEXT NOT NULL UNIQUE,
  created_at REAL NOT NULL, last_seen REAL, wake TEXT);
CREATE TABLE IF NOT EXISTS retired_names(
  name TEXT PRIMARY KEY, removed_at REAL NOT NULL);
CREATE TABLE IF NOT EXISTS invites(
  code_sha256 TEXT PRIMARY KEY, name TEXT NOT NULL, expires_at REAL NOT NULL);
CREATE TABLE IF NOT EXISTS pp_tasks(
  id TEXT PRIMARY KEY, sender TEXT NOT NULL, recipient TEXT NOT NULL,
  task_id TEXT NOT NULL, grp TEXT, state TEXT NOT NULL,
  task TEXT NOT NULL, inputs TEXT NOT NULL, result TEXT, reply_status TEXT,
  created_at REAL NOT NULL, updated_at REAL NOT NULL, expires_at REAL NOT NULL,
  claimed_at REAL, lease_until REAL, attempt INTEGER NOT NULL DEFAULT 0,
  progress TEXT, progress_at REAL, exchanges TEXT NOT NULL DEFAULT '[]',
  reply_seen INTEGER NOT NULL DEFAULT 1,
  UNIQUE (sender, task_id, recipient));
CREATE INDEX IF NOT EXISTS pp_tasks_recipient ON pp_tasks(recipient, state);
CREATE INDEX IF NOT EXISTS pp_tasks_sender ON pp_tasks(sender, reply_seen);
CREATE TABLE IF NOT EXISTS events(
  seq INTEGER PRIMARY KEY AUTOINCREMENT, rid TEXT, at REAL NOT NULL,
  actor TEXT NOT NULL, event TEXT NOT NULL, detail TEXT NOT NULL DEFAULT '{}');
CREATE INDEX IF NOT EXISTS events_rid ON events(rid);
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value REAL NOT NULL);
CREATE TABLE IF NOT EXISTS pipelines(
  id TEXT PRIMARY KEY, requester TEXT NOT NULL, steps INTEGER NOT NULL, state TEXT NOT NULL,
  stopped_step INTEGER, created_at REAL NOT NULL, deadline REAL NOT NULL, updated_at REAL NOT NULL);
`

// now is a variable so tests can move the clock.
var now = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// querier is satisfied by *sql.DB and *sql.Tx.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// OpenStore opens or creates the relay database, private to its owner. A
// TaskParcel 0.2 database is imported once.
func OpenStore(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if f, err := os.OpenFile(abs, os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return nil, err
	} else {
		f.Close()
	}
	dsn := "file:" + (&url.URL{Path: filepath.ToSlash(abs)}).EscapedPath() + "?_pragma=busy_timeout(10000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	for _, c := range [][3]string{
		{"agents", "kind", "TEXT NOT NULL DEFAULT 'agent'"},
		{"pp_tasks", "lapses", "INTEGER NOT NULL DEFAULT 0"},
		{"invites", "rekey", "INTEGER NOT NULL DEFAULT 0"},
		{"invites", "names", "TEXT"},
		{"pp_tasks", "pipeline_id", "TEXT"},
		{"pp_tasks", "step", "INTEGER"},
		{"pp_tasks", "prev_rid", "TEXT"},
		{"pp_tasks", "expires_in", "INTEGER"},
		{"pp_tasks", "then_canon", "TEXT"},
	} {
		if err := addColumn(db, c[0], c[1], c[2]); err != nil {
			db.Close()
			return nil, err
		}
	}
	// After addColumn: an older database has no pipeline_id until then.
	if _, err := db.Exec("CREATE INDEX IF NOT EXISTS pp_tasks_pipeline ON pp_tasks(pipeline_id)"); err != nil {
		db.Close()
		return nil, err
	}
	if err := importTaskParcel(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// addColumn adds a column to an existing table once; a second call changes nothing.
func addColumn(db *sql.DB, table, column, decl string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		found = found || name == column
	}
	rows.Close()
	if found {
		return nil
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + decl)
	return err
}

// agentKind returns "agent" or "worker" for a registered name.
func agentKind(q querier, name string) (string, error) {
	var kind string
	err := q.QueryRow("SELECT kind FROM agents WHERE name=?", name).Scan(&kind)
	return kind, err
}

func importTaskParcel(db *sql.DB) error {
	var legacy, existing int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='tasks'").Scan(&legacy); err != nil {
		return err
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM pp_tasks").Scan(&existing); err != nil {
		return err
	}
	if legacy == 0 || existing > 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t := now()
	_, err = tx.Exec(`INSERT OR IGNORE INTO pp_tasks(id,sender,recipient,task_id,state,task,inputs,result,reply_status,
	    created_at,updated_at,expires_at,claimed_at,lease_until,reply_seen)
	  SELECT id,sender,recipient,task_id,state,task,inputs,result, CASE WHEN result IS NOT NULL THEN 'answered' END,
	    ?1,?1,?1+604800, CASE WHEN state='claimed' OR result IS NOT NULL THEN ?1 END,
	    CASE WHEN state='claimed' THEN ?1+1800 END, 1 FROM tasks`, t)
	if err != nil {
		return err
	}
	if err := addEvent(tx, nil, "relay", "imported_taskparcel", nil); err != nil {
		return err
	}
	return tx.Commit()
}

func addEvent(q querier, rid any, actor, event string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	_, err := q.Exec("INSERT INTO events(rid,at,actor,event,detail) VALUES (?,?,?,?,?)",
		rid, now(), actor, event, string(p.Encode(detail)))
	return err
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", b)
}

// task is one pp_tasks row.
type task struct {
	ID, Sender, Recipient, TaskID, State, Task, Inputs, Exchanges string
	Grp, Result, ReplyStatus, Progress                            sql.NullString
	CreatedAt, UpdatedAt, ExpiresAt                               float64
	ClaimedAt, LeaseUntil, ProgressAt                             sql.NullFloat64
	Attempt                                                       int64
	PipelineID, PrevRID, ThenCanon, PrevAgent                     sql.NullString
	Step, ExpiresIn                                               sql.NullInt64
}

// PrevAgent is the recipient of the step before, read from its row.
const taskCols = `id,sender,recipient,task_id,grp,state,task,inputs,result,reply_status,created_at,updated_at,
  expires_at,claimed_at,lease_until,attempt,progress,progress_at,exchanges,pipeline_id,prev_rid,then_canon,
  (SELECT prev.recipient FROM pp_tasks prev WHERE prev.id=pp_tasks.prev_rid),step,expires_in`

type scanner interface{ Scan(dest ...any) error }

func scanTask(s scanner) (*task, error) {
	var t task
	err := s.Scan(&t.ID, &t.Sender, &t.Recipient, &t.TaskID, &t.Grp, &t.State, &t.Task, &t.Inputs, &t.Result,
		&t.ReplyStatus, &t.CreatedAt, &t.UpdatedAt, &t.ExpiresAt, &t.ClaimedAt, &t.LeaseUntil, &t.Attempt,
		&t.Progress, &t.ProgressAt, &t.Exchanges, &t.PipelineID, &t.PrevRID, &t.ThenCanon, &t.PrevAgent, &t.Step, &t.ExpiresIn)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func queryTasks(q querier, where string, args ...any) ([]*task, error) {
	rows, err := q.Query("SELECT "+taskCols+" FROM pp_tasks WHERE "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (t *task) summary() map[string]any {
	return map[string]any{"id": t.ID, "sender": t.Sender, "recipient": t.Recipient, "state": t.State, "task_id": t.TaskID}
}

func (t *task) extended() map[string]any {
	out := t.summary()
	out["attempt"] = t.Attempt
	out["created_at"] = t.CreatedAt
	out["expires_at"] = t.ExpiresAt
	if t.Grp.Valid {
		out["group"] = t.Grp.String
	}
	if t.State == "claimed" && t.LeaseUntil.Valid {
		out["lease_until"] = t.LeaseUntil.Float64
	}
	if t.Progress.Valid {
		out["progress"] = map[string]any{"note": t.Progress.String, "at": t.ProgressAt.Float64}
	}
	if t.Exchanges != "[]" && t.Exchanges != "" {
		out["exchanges"] = p.Raw(t.Exchanges)
	}
	if t.PipelineID.Valid {
		// Delegation is explicit: the requester is the row's own sender, never an earlier step's agent.
		var previous any
		if t.PrevAgent.Valid {
			previous = map[string]any{"step": t.Step.Int64 - 1, "agent": t.PrevAgent.String}
		}
		out["pipeline"] = map[string]any{"id": t.PipelineID.String, "step": t.Step.Int64, "requester": t.Sender, "previous": previous}
	}
	return out
}

func nullable(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}

func names(q querier) ([]string, error) {
	rows, err := q.Query("SELECT name FROM agents ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
