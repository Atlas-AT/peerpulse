package relay

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// openStates are the states of a pipeline row that has not ended.
const openStates = "('pending','queued','claimed','needs_input')"

// endTask moves a row's pipeline on after the caller has set the row's own final state, in the
// caller's transaction: an answer promotes the next step, any other end stops the pipeline.
// Rows outside a pipeline, and pipelines already final, are left alone.
func endTask(tx *sql.Tx, row *task, state string, t float64) ([]wakeup, error) {
	if !row.PipelineID.Valid {
		return nil, nil
	}
	pid, i := row.PipelineID.String, row.Step.Int64
	var pstate string
	var steps int64
	if err := tx.QueryRow("SELECT state, steps FROM pipelines WHERE id=?", pid).Scan(&pstate, &steps); err != nil {
		return nil, err
	}
	if pstate != "running" {
		return nil, nil
	}
	// The caller's copy predates the final state it just wrote.
	fresh, err := queryTasks(tx, "id=?", row.ID)
	if err != nil || len(fresh) != 1 {
		return nil, err
	}
	row = fresh[0]
	told := wakeup{row.Sender, "reply"}
	if state == "needs_input" {
		if err := failStep(tx, row.ID, "Pipeline steps cannot ask questions.", t); err != nil {
			return nil, err
		}
		state = "failed"
	}
	if state == "answered" && i == steps-1 {
		_, err := tx.Exec("UPDATE pipelines SET state='answered', updated_at=? WHERE id=?", t, pid)
		return []wakeup{told}, err
	}
	if state == "answered" {
		next, err := queryTasks(tx, "pipeline_id=? AND step=? AND state='pending'", pid, i+1)
		if err != nil {
			return nil, err
		}
		// Fail closed: without exactly one waiting next step nothing could ever end the pipeline.
		note, inputs, ok := "The next step is missing.", "", false
		if len(next) == 1 {
			note = "The result is too large to pass to the next step."
			inputs, ok = nextInputs(row, next[0])
		}
		if ok {
			if _, err := tx.Exec("UPDATE pp_tasks SET state='queued', inputs=?, expires_at=?, updated_at=? WHERE id=?",
				inputs, t+float64(next[0].ExpiresIn.Int64), t, next[0].ID); err != nil {
				return nil, err
			}
			if _, err := tx.Exec("UPDATE pp_tasks SET reply_seen=1 WHERE id=?", row.ID); err != nil {
				return nil, err
			}
			if err := addEvent(tx, next[0].ID, "relay", "promoted", map[string]any{"pipeline": pid, "step": i + 1}); err != nil {
				return nil, err
			}
			return []wakeup{{next[0].Recipient, "task"}}, nil
		}
		if err := failStep(tx, row.ID, note, t); err != nil {
			return nil, err
		}
		state = "failed"
	}
	// Any other end stops the pipeline here: every later row is cancelled and only this row is unseen.
	rest, err := queryTasks(tx, "pipeline_id=? AND id<>? AND state IN "+openStates, pid, row.ID)
	if err != nil {
		return nil, err
	}
	wakes := []wakeup{told}
	for _, r := range rest {
		if _, err := tx.Exec(`UPDATE pp_tasks SET state='cancelled', reply_status='cancelled', reply_seen=1, lease_until=NULL,
		    updated_at=? WHERE id=?`, t, r.ID); err != nil {
			return nil, err
		}
		if err := addEvent(tx, r.ID, "relay", "cancelled", map[string]any{"pipeline": pid, "stopped_step": i}); err != nil {
			return nil, err
		}
		if r.State == "claimed" {
			wakes = append(wakes, wakeup{r.Recipient, "task"})
		}
	}
	if _, err := tx.Exec("UPDATE pp_tasks SET reply_seen=0 WHERE id=?", row.ID); err != nil {
		return nil, err
	}
	_, err = tx.Exec("UPDATE pipelines SET state=?, stopped_step=?, updated_at=? WHERE id=?", state, i, t, pid)
	return wakes, err
}

// failStep turns a pipeline row into a failed reply with a relay note.
func failStep(tx *sql.Tx, rid, note string, t float64) error {
	result := string(p.Encode(map[string]any{"note": note, "files": []any{}}))
	_, err := tx.Exec(`UPDATE pp_tasks SET state='failed', reply_status='failed', result=?, lease_until=NULL,
	    progress=NULL, progress_at=NULL, reply_seen=0, updated_at=? WHERE id=?`, result, t, rid)
	return err
}

// nextInputs is the next step's frozen files, then the answered result's files, then
// previous-receipt.json, in stored wire form. ok is false when they do not fit one request.
func nextInputs(row, next *task) (string, bool) {
	res, _ := parsed(row.Result.String).(map[string]any)
	files, err := p.CheckFiles(res["files"])
	if err != nil {
		return "", false
	}
	var size int64
	for _, f := range files {
		size += f.Size
	}
	if size > p.MaxBytes-64*1024 {
		return "", false
	}
	receipt := p.Indent(map[string]any{"version": 1, "task_id": row.TaskID, "artifacts": p.Metadata(files)})
	own, _ := parsed(next.Inputs).([]any)
	all := slices.Concat(own, res["files"].([]any), []any{p.NewFile(p.PreviousReceiptName, receipt).Wire()})
	encoded := string(p.Encode(all))
	// The promoted row must pass the same checks as any stored inputs.
	if _, err := p.CheckFiles(parsed(encoded)); err != nil {
		return "", false
	}
	return encoded, true
}

// cancelPipeline lets the requester stop a running pipeline at its current step, claimed or not.
func (s *Server) cancelPipeline(name, id string, r *http.Request) (any, []wakeup, error) {
	notFound := fail(404, "Pipeline not found.")
	if !p.RID.MatchString(id) {
		return nil, nil, notFound
	}
	// The body is read before the write lock is taken, so a slow client cannot hold it.
	d, err := s.body(r)
	if err != nil {
		return nil, nil, err
	}
	if len(d) != 0 {
		return nil, nil, fail(400, "Unexpected cancel fields.")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRow("SELECT state FROM pipelines WHERE id=? AND requester=?", id, name).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, notFound
	} else if err != nil {
		return nil, nil, err
	}
	current, err := queryTasks(tx, "pipeline_id=? AND state IN ('queued','claimed','needs_input')", id)
	if err != nil {
		return nil, nil, err
	}
	if state != "running" || len(current) != 1 {
		return nil, nil, fail(409, "Only a running pipeline can be cancelled.")
	}
	wakes, err := cancelRow(tx, current[0], name, now())
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	v, err := s.pipeline(name, id)
	return v, wakes, err
}

// cancelRow cancels an open row as actor and ends its pipeline; a claiming recipient is woken.
func cancelRow(tx *sql.Tx, row *task, actor string, t float64) ([]wakeup, error) {
	if _, err := tx.Exec(`UPDATE pp_tasks SET state='cancelled', reply_status='cancelled', reply_seen=1, lease_until=NULL,
	    updated_at=? WHERE id=?`, t, row.ID); err != nil {
		return nil, err
	}
	var wakes []wakeup
	event := "cancelled"
	if row.State == "claimed" {
		event = "cancelled_claimed"
		wakes = append(wakes, wakeup{row.Recipient, "task"})
	}
	if err := addEvent(tx, row.ID, actor, event, nil); err != nil {
		return nil, err
	}
	w, err := endTask(tx, row, "cancelled", t)
	return append(wakes, w...), err
}

// handedOut is SQL true for a row its recipient has been given: not pending, and not a later step
// whose step before never answered (cancelled while it waited). alias names the pp_tasks row.
func handedOut(alias string) string {
	return fmt.Sprintf(`(%[1]s.state<>'pending' AND (%[1]s.prev_rid IS NULL OR
	    (SELECT prev.state FROM pp_tasks prev WHERE prev.id=%[1]s.prev_rid)='answered'))`, alias)
}
