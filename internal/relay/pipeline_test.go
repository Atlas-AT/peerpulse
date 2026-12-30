package relay

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// pipelineServer registers alice (the requester) and bob, jarvis and kitt.
func pipelineServer(t *testing.T) (*Server, string, map[string]string) {
	t.Helper()
	s, base := newTestServer(t, Options{SweepEvery: time.Minute})
	tok := map[string]string{}
	for _, name := range []string{"alice", "bob", "jarvis", "kitt"} {
		tok[name] = agent(t, s, name)
	}
	return s, base, tok
}

func contract(id string, expected ...string) map[string]any {
	ex := []any{}
	for _, e := range expected {
		ex = append(ex, e)
	}
	return map[string]any{"task_id": id, "scope": "s", "allowed": []any{"a"}, "not_allowed": []any{"b"}, "expected_files": ex}
}

func wire(names ...string) []any {
	out := []any{}
	for _, n := range names {
		out = append(out, p.NewFile(n, []byte(n+"\n")).Wire())
	}
	return out
}

// threeSteps is alice → bob (a.txt) → jarvis (b.txt) → kitt.
func threeSteps() map[string]any {
	return map[string]any{"to": "bob", "task": contract("t0", "a.txt"), "files": wire("in.txt"), "then": []any{
		map[string]any{"to": "jarvis", "task": contract("t1", "b.txt"), "files": wire("notes.txt"), "expires_in": 3600},
		map[string]any{"to": "kitt", "task": contract("t2"), "files": []any{}},
	}}
}

func post(t *testing.T, base, token, path string, body any) (int, map[string]any) {
	t.Helper()
	return do(t, "POST", base+path, token, "", string(p.Encode(body)))
}

func rowCount(t *testing.T, s *Server) (n int) {
	t.Helper()
	if err := s.DB().QueryRow("SELECT COUNT(*) FROM pp_tasks").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func stepIDs(t *testing.T, v map[string]any) []string {
	t.Helper()
	var ids []string
	for _, st := range v["steps"].([]any) {
		ids = append(ids, st.(map[string]any)["id"].(string))
	}
	return ids
}

func TestSendThenCreatesPendingSteps(t *testing.T) {
	s, base, tok := pipelineServer(t)
	code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	if code != 200 {
		t.Fatalf("send -> %d %v", code, v)
	}
	pid, _ := v["pipeline"].(string)
	if !p.RID.MatchString(pid) || v["reused"] != false {
		t.Fatalf("send = %v", v)
	}
	steps := v["steps"].([]any)
	wantInputs := []string{`["in.txt"]`, `["a.txt","notes.txt","previous-receipt.json"]`, `["b.txt","previous-receipt.json"]`}
	wantTo := []string{"bob", "jarvis", "kitt"}
	for i, st := range steps {
		m := st.(map[string]any)
		if m["step"] != float64(i) || m["to"] != wantTo[i] || js(m["inputs"]) != wantInputs[i] {
			t.Errorf("step %d = %v", i, m)
		}
	}
	if len(steps) != 3 || steps[0].(map[string]any)["id"] != v["id"] {
		t.Fatalf("steps = %v (id %v)", steps, v["id"])
	}
	var requester, state string
	var n int
	var created, deadline float64
	if err := s.DB().QueryRow("SELECT requester, steps, state, created_at, deadline FROM pipelines WHERE id=?", pid).
		Scan(&requester, &n, &state, &created, &deadline); err != nil {
		t.Fatal(err)
	}
	if requester != "alice" || n != 3 || state != "running" || deadline != created+604800 {
		t.Fatalf("pipeline row = %s %d %s %v %v", requester, n, state, created, deadline)
	}
	prev := ""
	for i, id := range stepIDs(t, v) {
		var sender, st string
		var step, expiresIn int64
		var prevRID *string
		var expiresAt float64
		if err := s.DB().QueryRow("SELECT sender, state, step, prev_rid, expires_at, expires_in FROM pp_tasks WHERE id=? AND pipeline_id=?", id, pid).
			Scan(&sender, &st, &step, &prevRID, &expiresAt, &expiresIn); err != nil {
			t.Fatal(err)
		}
		wantState := "pending"
		if i == 0 {
			wantState = "queued"
		}
		if sender != "alice" || st != wantState || step != int64(i) {
			t.Errorf("row %d: sender %s state %s step %d", i, sender, st, step)
		}
		if (i == 0) != (prevRID == nil) || (prevRID != nil && *prevRID != prev) {
			t.Errorf("row %d prev_rid = %v, want %s", i, prevRID, prev)
		}
		if i > 0 && expiresAt != deadline {
			t.Errorf("row %d expires_at %v, want the deadline %v", i, expiresAt, deadline)
		}
		if i == 1 && expiresIn != 3600 {
			t.Errorf("row 1 expires_in = %d", expiresIn)
		}
		prev = id
	}
	// The sent event names the pipeline and step.
	var detail string
	if err := s.DB().QueryRow("SELECT detail FROM events WHERE rid=? AND event='sent'", stepIDs(t, v)[2]).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if want := `{"files":0,"group":null,"pipeline":"` + pid + `","step":2,"to":"kitt"}`; detail != want {
		t.Fatalf("sent detail = %s, want %s", detail, want)
	}
}

func TestPendingInvisibleToRecipient(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	rid := stepIDs(t, v)[1]
	if _, err := s.DB().Exec("UPDATE agents SET kind='worker' WHERE name='jarvis'"); err != nil {
		t.Fatal(err)
	}
	same := snapshot(t, s, rid)
	if code, m := do(t, "GET", base+"/v1/inbox", tok["jarvis"], "", ""); code != 200 || len(m["tasks"].([]any)) != 0 {
		t.Fatalf("inbox -> %d %v", code, m)
	}
	if code, m := do(t, "GET", base+"/v1/poll", tok["jarvis"], "", ""); code != 200 || len(m["tasks"].([]any)) != 0 {
		t.Fatalf("poll -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", tok["jarvis"], "", `{}`); code != 409 {
		t.Fatalf("claim -> %d %v", code, m)
	}
	if code, m := do(t, "GET", base+"/v1/tasks/"+rid, tok["jarvis"], "", ""); code != 404 {
		t.Fatalf("GET -> %d %v", code, m)
	}
	if code, m := do(t, "GET", base+"/v1/tasks/"+rid+"/inputs", tok["jarvis"], "", ""); code != 404 {
		t.Fatalf("inputs -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+rid+"/release", tok["jarvis"], "", `{"attempt":0}`); code != 409 {
		t.Fatalf("release -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", tok["jarvis"], "", `{"note":"x","files":[],"status":"declined","attempt":0}`); code != 409 {
		t.Fatalf("reply -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", tok["jarvis"], "", `{"note":"x","attempt":0}`); code != 409 {
		t.Fatalf("progress -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+rid+"/cancel", tok["alice"], "", `{}`); code != 409 {
		t.Fatalf("cancel -> %d %v", code, m)
	}
	if code, m := do(t, "GET", base+"/v1/history", tok["jarvis"], "", ""); code != 200 || len(m["events"].([]any)) != 0 {
		t.Fatalf("history -> %d %v", code, m)
	}
	if code, m := do(t, "GET", base+"/v1/agents", tok["alice"], "", ""); code == 200 {
		for _, a := range m["agents"].([]any) {
			if e := a.(map[string]any); e["name"] == "jarvis" && e["queued"] != float64(0) {
				t.Fatalf("roster counts a pending row: %v", e)
			}
		}
	}
	same()
	// The requester still sees its own row.
	if code, m := do(t, "GET", base+"/v1/tasks/"+rid, tok["alice"], "", ""); code != 200 || m["state"] != "pending" {
		t.Fatalf("requester GET -> %d %v", code, m)
	}
}

func TestThenNameCollisionRefused(t *testing.T) {
	s, base, tok := pipelineServer(t)
	for name, change := range map[string]func(d map[string]any){
		"previous expected": func(d map[string]any) { thenStep(d, 0)["files"] = wire("a.txt") },
		"previous case":     func(d map[string]any) { thenStep(d, 0)["files"] = wire("A.TXT") },
		"parent of previous": func(d map[string]any) {
			d["task"] = contract("t0", "a/x.txt")
			thenStep(d, 0)["files"] = wire("a")
		},
		"receipt":           func(d map[string]any) { thenStep(d, 0)["files"] = wire("previous-receipt.json") },
		"receipt folder":    func(d map[string]any) { thenStep(d, 0)["files"] = wire("previous-receipt.json/x") },
		"receipt expected":  func(d map[string]any) { thenStep(d, 0)["task"] = contract("t1", "Previous-Receipt.json") },
		"empty non-final":   func(d map[string]any) { thenStep(d, 0)["task"] = contract("t1") },
		"empty first":       func(d map[string]any) { d["task"] = contract("t0") },
		"too many inputs":   func(d map[string]any) { thenStep(d, 0)["files"] = wire("1", "2", "3", "4", "5", "6", "7") },
		"same task id":      func(d map[string]any) { thenStep(d, 1)["task"] = contract("t1") },
		"to self":           func(d map[string]any) { thenStep(d, 1)["to"] = "alice" },
		"to unknown":        func(d map[string]any) { thenStep(d, 1)["to"] = "nobody" },
		"bad expiry":        func(d map[string]any) { thenStep(d, 1)["expires_in"] = 10 },
		"group key in then": func(d map[string]any) { thenStep(d, 1)["group"] = "g" },
		"empty then":        func(d map[string]any) { d["then"] = []any{} },
		"then not a list":   func(d map[string]any) { d["then"] = map[string]any{} },
	} {
		d := threeSteps()
		change(d)
		if code, v := post(t, base, tok["alice"], "/v1/tasks", d); code != 400 {
			t.Errorf("%s -> %d %v", name, code, v)
		}
	}
	if n := rowCount(t, s); n != 0 {
		t.Fatalf("%d rows written", n)
	}
	// A later step whose task id the requester already used is a conflict, and nothing is written.
	if code, v := post(t, base, tok["alice"], "/v1/tasks", map[string]any{"to": "kitt", "task": contract("t2"), "files": []any{}}); code != 200 {
		t.Fatalf("plain send -> %d %v", code, v)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps()); code != 409 {
		t.Fatalf("reused step id -> %d %v", code, v)
	}
	if n := rowCount(t, s); n != 1 {
		t.Fatalf("%d rows after the conflict", n)
	}
}

func thenStep(d map[string]any, i int) map[string]any { return d["then"].([]any)[i].(map[string]any) }

func TestThenReplayIdempotent(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, first := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	code, again := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	if code != 200 || again["reused"] != true || again["pipeline"] != first["pipeline"] || again["id"] != first["id"] ||
		js(again["steps"]) != js(first["steps"]) {
		t.Fatalf("replay -> %d %v, first %v", code, again, first)
	}
	changed := threeSteps()
	thenStep(changed, 1)["task"].(map[string]any)["scope"] = "other"
	if code, v := post(t, base, tok["alice"], "/v1/tasks", changed); code != 409 {
		t.Fatalf("changed then -> %d %v", code, v)
	}
	plain := threeSteps()
	delete(plain, "then")
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain); code != 409 {
		t.Fatalf("without then -> %d %v", code, v)
	}
	// A plain send identical to a later step's frozen contract is not that step.
	if code, v := post(t, base, tok["alice"], "/v1/tasks", map[string]any{"to": "kitt", "task": contract("t2"), "files": []any{}}); code != 409 {
		t.Fatalf("plain send matching step 2 -> %d %v", code, v)
	}
	if n := rowCount(t, s); n != 3 {
		t.Fatalf("%d rows", n)
	}
	var pipelines int
	s.DB().QueryRow("SELECT COUNT(*) FROM pipelines").Scan(&pipelines)
	if pipelines != 1 {
		t.Fatalf("%d pipelines", pipelines)
	}
}

func TestNineStepsRefused(t *testing.T) {
	_, base, tok := pipelineServer(t)
	build := func(extra int) map[string]any {
		then := []any{}
		for i := 1; i <= extra; i++ {
			to := []string{"jarvis", "kitt"}[i%2]
			then = append(then, map[string]any{"to": to, "task": contract("t"+string(rune('0'+i)), "o.txt"), "files": []any{}})
		}
		return map[string]any{"to": "bob", "task": contract("t0", "o.txt"), "files": []any{}, "then": then}
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", build(8)); code != 400 {
		t.Fatalf("nine steps -> %d %v", code, v)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", build(7)); code != 200 || len(v["steps"].([]any)) != 8 {
		t.Fatalf("eight steps -> %d %v", code, v)
	}
}

func TestGroupAndThenRefused(t *testing.T) {
	s, base, tok := pipelineServer(t)
	d := threeSteps()
	d["group"] = "g1"
	if code, v := post(t, base, tok["alice"], "/v1/tasks", d); code != 400 {
		t.Fatalf("group and then -> %d %v", code, v)
	}
	if n := rowCount(t, s); n != 0 {
		t.Fatalf("%d rows", n)
	}
}

func TestStepCarriesDelegation(t *testing.T) {
	_, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	code, c0 := do(t, "POST", base+"/v1/tasks/"+ids[0]+"/claim", tok["bob"], "", `{}`)
	if want := `{"id":"` + pid + `","previous":null,"requester":"alice","step":0}`; code != 200 || js(c0["pipeline"]) != want {
		t.Fatalf("step 0 claim -> %d %v", code, c0["pipeline"])
	}
	if code, r := post(t, base, tok["bob"], "/v1/tasks/"+ids[0]+"/reply", map[string]any{"note": "ok", "files": wire("a.txt")}); code != 200 {
		t.Fatalf("step 0 reply -> %d %v", code, r)
	}
	want := `{"id":"` + pid + `","previous":{"agent":"bob","step":0},"requester":"alice","step":1}`
	_, inbox := do(t, "GET", base+"/v1/inbox", tok["jarvis"], "", "")
	if tasks := inbox["tasks"].([]any); len(tasks) != 1 || js(tasks[0].(map[string]any)["pipeline"]) != want ||
		tasks[0].(map[string]any)["sender"] != "alice" {
		t.Fatalf("inbox = %v", inbox)
	}
	code, c1 := do(t, "POST", base+"/v1/tasks/"+ids[1]+"/claim", tok["jarvis"], "", `{}`)
	if code != 200 || js(c1["pipeline"]) != want || c1["sender"] != "alice" {
		t.Fatalf("step 1 claim -> %d %v", code, c1)
	}
	if _, g := do(t, "GET", base+"/v1/tasks/"+ids[1], tok["jarvis"], "", ""); js(g["pipeline"]) != want {
		t.Fatalf("GET pipeline = %v", g["pipeline"])
	}
	// No endpoint takes a sender or requester.
	for _, key := range []string{"sender", "requester"} {
		d := threeSteps()
		d["task"] = contract("x0", "a.txt")
		d[key] = "bob"
		if code, v := post(t, base, tok["alice"], "/v1/tasks", d); code != 400 {
			t.Fatalf("send with %s -> %d %v", key, code, v)
		}
		d = threeSteps()
		d["task"] = contract("x0", "a.txt")
		thenStep(d, 0)[key] = "bob"
		if code, v := post(t, base, tok["alice"], "/v1/tasks", d); code != 400 {
			t.Fatalf("then entry with %s -> %d %v", key, code, v)
		}
	}
}

func TestGetPipeline(t *testing.T) {
	_, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	code, g := do(t, "GET", base+"/v1/pipelines/"+pid, tok["alice"], "", "")
	if code != 200 || g["id"] != pid || g["state"] != "running" || g["stopped_step"] != nil {
		t.Fatalf("GET -> %d %v", code, g)
	}
	steps := g["steps"].([]any)
	for i, st := range steps {
		m := st.(map[string]any)
		want := "pending"
		if i == 0 {
			want = "queued"
		}
		if m["step"] != float64(i) || m["id"] != ids[i] || m["state"] != want || m["receipt"] != nil {
			t.Errorf("step %d = %v", i, m)
		}
	}
	// Step 0 answered: its receipt appears.
	do(t, "POST", base+"/v1/tasks/"+ids[0]+"/claim", tok["bob"], "", `{}`)
	reply := map[string]any{"note": "ok", "files": wire("a.txt")}
	if code, r := post(t, base, tok["bob"], "/v1/tasks/"+ids[0]+"/reply", reply); code != 200 {
		t.Fatalf("reply -> %d %v", code, r)
	}
	_, g = do(t, "GET", base+"/v1/pipelines/"+pid, tok["alice"], "", "")
	r0, _ := g["steps"].([]any)[0].(map[string]any)["receipt"].(map[string]any)
	f := p.NewFile("a.txt", []byte("a.txt\n"))
	want := `[{"path":"a.txt","sha256":"` + f.SHA256 + `","size":6}]`
	if r0["version"] != float64(1) || r0["task_id"] != "t0" || js(r0["artifacts"]) != want {
		t.Fatalf("receipt = %v", r0)
	}
	for _, who := range []string{"bob", "jarvis"} {
		if code, m := do(t, "GET", base+"/v1/pipelines/"+pid, tok[who], "", ""); code != 404 {
			t.Fatalf("%s GET -> %d %v", who, code, m)
		}
	}
	if code, _ := do(t, "GET", base+"/v1/pipelines/"+ids[0], tok["alice"], "", ""); code != 404 {
		t.Fatalf("unknown id -> %d", code)
	}
	if code, _ := do(t, "GET", base+"/v1/pipelines/..", tok["alice"], "", ""); code != 404 {
		t.Fatalf("bad id -> %d", code)
	}
}

// js encodes a decoded JSON value with sorted keys.
func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// answerStep claims rid as who and replies with status and files; it fails the test on any refusal.
func answerStep(t *testing.T, base, token, rid, status string, files []any) map[string]any {
	t.Helper()
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", token, "", `{}`); code != 200 {
		t.Fatalf("claim %s -> %d %v", rid, code, v)
	}
	code, v := post(t, base, token, "/v1/tasks/"+rid+"/reply", map[string]any{"note": "n", "files": files, "status": status})
	if code != 200 {
		t.Fatalf("reply %s -> %d %v", rid, code, v)
	}
	return v
}

type rowState struct {
	state string
	seen  int
}

func rowStates(t *testing.T, s *Server, ids []string) []rowState {
	t.Helper()
	var out []rowState
	for _, id := range ids {
		var r rowState
		if err := s.DB().QueryRow("SELECT state, reply_seen FROM pp_tasks WHERE id=?", id).Scan(&r.state, &r.seen); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func pipelineState(t *testing.T, s *Server, pid string) (state string, stopped any) {
	t.Helper()
	var st sql.NullInt64
	if err := s.DB().QueryRow("SELECT state, stopped_step FROM pipelines WHERE id=?", pid).Scan(&state, &st); err != nil {
		t.Fatal(err)
	}
	if st.Valid {
		return state, st.Int64
	}
	return state, nil
}

func unseen(t *testing.T, s *Server, who string) (n int) {
	t.Helper()
	s.DB().QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE sender=? AND reply_seen=0", who).Scan(&n)
	return n
}

// stopped checks the pipeline ended in state at step, with rows in the given states and only that step unseen.
func stopped(t *testing.T, s *Server, pid string, ids []string, state string, step int64, rows ...string) {
	t.Helper()
	if st, at := pipelineState(t, s, pid); st != state || at != step {
		t.Fatalf("pipeline = %s at %v, want %s at %d", st, at, state, step)
	}
	got := rowStates(t, s, ids)
	for i, want := range rows {
		wantSeen := 1
		if int64(i) == step {
			wantSeen = 0
		}
		if got[i].state != want || got[i].seen != wantSeen {
			t.Errorf("row %d = %+v, want %s seen %d", i, got[i], want, wantSeen)
		}
	}
	if n := unseen(t, s, "alice"); n != 1 {
		t.Errorf("requester has %d unseen replies, want 1", n)
	}
}

// sweepAt runs one sweep at the given clock without a sleep gap.
func sweepAt(t *testing.T, s *Server, at float64) {
	t.Helper()
	setNow(t, at)
	if _, err := s.DB().Exec("INSERT INTO meta(key,value) VALUES('last_sweep',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", at-1); err != nil {
		t.Fatal(err)
	}
	s.sweep()
}

func fileData(t *testing.T, files []any, name string) []byte {
	t.Helper()
	for _, f := range files {
		m := f.(map[string]any)
		if m["path"] == name {
			b, err := base64.StdEncoding.DecodeString(m["data"].(string))
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
	}
	t.Fatalf("no %s in %v", name, files)
	return nil
}

func TestPipelineAdvancesWithReceipt(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	setNow(t, T+100)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	if got := rowStates(t, s, ids); got[0] != (rowState{"answered", 1}) || got[1].state != "queued" || got[2].state != "pending" {
		t.Fatalf("rows = %+v", got)
	}
	if _, expires, _ := times(t, s, ids[1]); expires != T+100+3600 {
		t.Fatalf("step 1 expires_at = %v, want %v", expires, T+100+3600)
	}
	if n := unseen(t, s, "alice"); n != 0 {
		t.Fatalf("requester told of an intermediate step: %d unseen", n)
	}
	_, res := do(t, "GET", base+"/v1/tasks/"+ids[0]+"/result", tok["alice"], "", "")
	answerStep(t, base, tok["jarvis"], ids[1], "answered", wire("b.txt"))
	_, in := do(t, "GET", base+"/v1/tasks/"+ids[1]+"/inputs", tok["jarvis"], "", "")
	files := in["files"].([]any)
	var names []string
	for _, f := range files {
		names = append(names, f.(map[string]any)["path"].(string))
	}
	if js(names) != `["notes.txt","a.txt","previous-receipt.json"]` {
		t.Fatalf("step 1 inputs = %v", names)
	}
	if !bytes.Equal(fileData(t, files, "a.txt"), []byte("a.txt\n")) {
		t.Fatal("step 1 a.txt differs from step 0's result")
	}
	receipt := fileData(t, files, "previous-receipt.json")
	var got any
	if err := json.Unmarshal(receipt, &got); err != nil || js(got) != js(res["receipt"]) || !bytes.HasSuffix(receipt, []byte("}\n")) {
		t.Fatalf("previous-receipt.json = %s, want %v", receipt, res["receipt"])
	}
	// Stored inputs pass the same checks fetch and verify rely on.
	if stored, _ := p.ParseJSON([]byte(js(files))); stored == nil {
		t.Fatal("inputs do not parse")
	} else if _, err := p.CheckFiles(stored); err != nil {
		t.Fatal(err)
	}
	answerStep(t, base, tok["kitt"], ids[2], "answered", []any{})
	if st, at := pipelineState(t, s, pid); st != "answered" || at != nil {
		t.Fatalf("pipeline = %s at %v", st, at)
	}
	if got := rowStates(t, s, ids); got[1].seen != 1 || got[2] != (rowState{"answered", 0}) || unseen(t, s, "alice") != 1 {
		t.Fatalf("rows = %+v", got)
	}
	// A replay still lists each step's own inputs.
	if _, again := post(t, base, tok["alice"], "/v1/tasks", threeSteps()); js(again["steps"]) != js(v["steps"]) {
		t.Fatalf("replay steps = %v, want %v", again["steps"], v["steps"])
	}
}

func TestStepSenderIsRequester(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	ids := stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	_, inbox := do(t, "GET", base+"/v1/inbox", tok["jarvis"], "", "")
	tasks := inbox["tasks"].([]any)
	if len(tasks) != 1 || tasks[0].(map[string]any)["sender"] != "alice" {
		t.Fatalf("inbox = %v", inbox)
	}
	var sender string
	s.DB().QueryRow("SELECT sender FROM pp_tasks WHERE id=?", ids[1]).Scan(&sender)
	if sender != "alice" {
		t.Fatalf("sender = %s", sender)
	}
}

func TestPipelineStopsOnDecline(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	answerStep(t, base, tok["jarvis"], ids[1], "declined", []any{})
	stopped(t, s, pid, ids, "declined", 1, "answered", "declined", "cancelled")
	if code, m := do(t, "POST", base+"/v1/tasks/"+ids[2]+"/claim", tok["kitt"], "", `{}`); code != 409 {
		t.Fatalf("claim -> %d %v", code, m)
	}
	if _, m := do(t, "GET", base+"/v1/inbox", tok["kitt"], "", ""); len(m["tasks"].([]any)) != 0 {
		t.Fatalf("inbox = %v", m)
	}
	// A step that was never handed out stays invisible to its recipient once cancelled.
	if code, m := do(t, "GET", base+"/v1/tasks/"+ids[2], tok["kitt"], "", ""); code != 404 {
		t.Fatalf("GET never-promoted step -> %d %v", code, m)
	}
	if _, m := do(t, "GET", base+"/v1/history", tok["kitt"], "", ""); len(m["events"].([]any)) != 0 {
		t.Fatalf("history = %v", m)
	}
	// A step that was handed out stays visible to its recipient.
	if code, m := do(t, "GET", base+"/v1/tasks/"+ids[1], tok["jarvis"], "", ""); code != 200 {
		t.Fatalf("GET promoted step -> %d %v", code, m)
	}
	// endTask is a no-op once the pipeline is final.
	same := snapshot(t, s, ids[2])
	tx, _ := s.DB().Begin()
	row, _ := loadTask(tx, ids[1], "alice")
	if w, err := endTask(tx, row, "declined", now()); err != nil || len(w) != 0 {
		t.Fatalf("second endTask -> %v, %v", w, err)
	}
	tx.Commit()
	same()
	stopped(t, s, pid, ids, "declined", 1, "answered", "declined", "cancelled")
}

func TestNeedsInputFailsStep(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	if r := answerStep(t, base, tok["bob"], ids[0], "needs_input", []any{}); r["state"] != "failed" {
		t.Fatalf("reply = %v", r)
	}
	stopped(t, s, pid, ids, "failed", 0, "failed", "cancelled", "cancelled")
	var result string
	s.DB().QueryRow("SELECT result FROM pp_tasks WHERE id=?", ids[0]).Scan(&result)
	if result != `{"files":[],"note":"Pipeline steps cannot ask questions."}` {
		t.Fatalf("result = %s", result)
	}
}

func TestRemoveEndsPipelineOnce(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	do(t, "POST", base+"/v1/tasks/"+ids[1]+"/claim", tok["jarvis"], "", `{}`)
	notified, err := Remove(s.DB(), "jarvis")
	if err != nil || js(notified) != `["alice"]` {
		t.Fatalf("Remove -> %v, %v", notified, err)
	}
	stopped(t, s, pid, ids, "cancelled", 1, "answered", "cancelled", "cancelled")
	_, m := do(t, "GET", base+"/v1/poll", tok["alice"], "", "")
	if r := m["replies"].([]any); len(r) != 1 || r[0].(map[string]any)["id"] != ids[1] {
		t.Fatalf("poll replies = %v", r)
	}
}

// Removing a later step's recipient, step 0's recipient, or the requester ends the pipeline at its current step.
func TestRemoveEndsPipelineAtAnyStep(t *testing.T) {
	for _, who := range []string{"kitt", "bob", "alice"} {
		s, base, tok := pipelineServer(t)
		_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
		pid, ids := v["pipeline"].(string), stepIDs(t, v)
		if _, err := Remove(s.DB(), who); err != nil {
			t.Fatal(err)
		}
		if st, at := pipelineState(t, s, pid); st != "cancelled" || at != int64(0) {
			t.Fatalf("remove %s: pipeline = %s at %v", who, st, at)
		}
		var open int
		s.DB().QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE state IN ('pending','queued','claimed','needs_input')").Scan(&open)
		if open != 0 {
			t.Fatalf("remove %s: %d open rows", who, open)
		}
		if who != "alice" {
			stopped(t, s, pid, ids, "cancelled", 0, "cancelled", "cancelled", "cancelled")
		}
	}
}

func TestPipelineDeadlineExpires(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	// Step 1's own expiry is later than the pipeline's deadline, so only the deadline can end it.
	s.DB().Exec("UPDATE pp_tasks SET expires_at=? WHERE id=?", T+30*86400, ids[1])
	sweepAt(t, s, T+604799)
	if st, _ := pipelineState(t, s, pid); st != "running" {
		t.Fatalf("pipeline ended early: %s", st)
	}
	sweepAt(t, s, T+604801)
	stopped(t, s, pid, ids, "expired", 1, "answered", "expired", "cancelled")
}

func TestPromotedStepExpiresOnItsOwn(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	sweepAt(t, s, T+3601)
	stopped(t, s, pid, ids, "expired", 1, "answered", "expired", "cancelled")
}

func TestLapseAtMaxEndsPipeline(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, tok := pipelineServer(t)
	s.opts.MaxAttempts = 1
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	do(t, "POST", base+"/v1/tasks/"+ids[0]+"/claim", tok["bob"], "", `{}`)
	lapseFrom(t, s, T)
	stopped(t, s, pid, ids, "failed", 0, "failed", "cancelled", "cancelled")
	// A worker's release at the cap ends the pipeline the same way.
	_, v = post(t, base, tok["alice"], "/v1/tasks", map[string]any{"to": "jarvis", "task": contract("r0", "a.txt"), "files": []any{},
		"then": []any{map[string]any{"to": "kitt", "task": contract("r1"), "files": []any{}}}})
	pid, ids = v["pipeline"].(string), stepIDs(t, v)
	s.DB().Exec("UPDATE agents SET kind='worker' WHERE name='jarvis'")
	do(t, "POST", base+"/v1/tasks/"+ids[0]+"/claim", tok["jarvis"], "", `{}`)
	if code, m := do(t, "POST", base+"/v1/tasks/"+ids[0]+"/release", tok["jarvis"], "", `{"attempt":0}`); code != 200 || m["state"] != "failed" {
		t.Fatalf("release -> %d %v", code, m)
	}
	if st, at := pipelineState(t, s, pid); st != "failed" || at != int64(0) {
		t.Fatalf("pipeline = %s at %v", st, at)
	}
	if got := rowStates(t, s, ids); got[1].state != "cancelled" {
		t.Fatalf("rows = %+v", got)
	}
}

func TestCancelPipelineMidClaim(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	do(t, "POST", base+"/v1/tasks/"+ids[1]+"/claim", tok["jarvis"], "", `{}`)
	for _, who := range []string{"jarvis", "bob", "kitt"} {
		if code, m := do(t, "POST", base+"/v1/pipelines/"+pid+"/cancel", tok[who], "", `{}`); code != 404 {
			t.Fatalf("%s cancel -> %d %v", who, code, m)
		}
	}
	if code, m := do(t, "POST", base+"/v1/pipelines/"+pid+"/cancel", tok["alice"], "", `{"x":1}`); code != 400 {
		t.Fatalf("cancel with fields -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/pipelines/"+pid+"/cancel", tok["alice"], "", `{}`); code != 200 || m["state"] != "cancelled" {
		t.Fatalf("cancel -> %d %v", code, m)
	}
	stopped(t, s, pid, ids, "cancelled", 1, "answered", "cancelled", "cancelled")
	if code, m := do(t, "POST", base+"/v1/tasks/"+ids[1]+"/progress", tok["jarvis"], "", `{"note":"n"}`); code != 409 || m["state"] != "cancelled" {
		t.Fatalf("progress -> %d %v", code, m)
	}
	if code, m := do(t, "POST", base+"/v1/pipelines/"+pid+"/cancel", tok["alice"], "", `{}`); code != 409 {
		t.Fatalf("second cancel -> %d %v", code, m)
	}
	stopped(t, s, pid, ids, "cancelled", 1, "answered", "cancelled", "cancelled")
}

// A plain task cancel of step 0 by the requester ends the pipeline.
func TestCancelStepZeroEndsPipeline(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	if code, m := do(t, "POST", base+"/v1/tasks/"+ids[0]+"/cancel", tok["alice"], "", `{}`); code != 200 {
		t.Fatalf("cancel -> %d %v", code, m)
	}
	stopped(t, s, pid, ids, "cancelled", 0, "cancelled", "cancelled", "cancelled")
}

func TestRelayRestartMidPipeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.sqlite3")
	open := func() (*Server, string) {
		s, err := Listen(path, 0, Options{SweepEvery: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		go s.Serve()
		return s, "http://127.0.0.1:" + strconv.Itoa(s.Port())
	}
	s, base := open()
	tok := map[string]string{}
	for _, name := range []string{"alice", "bob", "jarvis", "kitt"} {
		tok[name] = agent(t, s, name)
	}
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	ids := stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	s.Close()
	s, base = open()
	defer s.Close()
	s.sweep()
	var queued, promoted int
	s.DB().QueryRow("SELECT COUNT(*) FROM pp_tasks WHERE state='queued'").Scan(&queued)
	s.DB().QueryRow("SELECT COUNT(*) FROM events WHERE rid=? AND event='promoted'", ids[1]).Scan(&promoted)
	if got := rowStates(t, s, ids); got[1].state != "queued" || queued != 1 || promoted != 1 {
		t.Fatalf("rows %+v, %d queued, %d promoted", got, queued, promoted)
	}
	if code, m := do(t, "POST", base+"/v1/tasks/"+ids[1]+"/claim", tok["jarvis"], "", `{}`); code != 200 {
		t.Fatalf("claim after restart -> %d %v", code, m)
	}
}

func big(name string, n int) []any {
	return []any{p.NewFile(name, bytes.Repeat([]byte{'x'}, n)).Wire()}
}

func TestOversizeIntermediateFails(t *testing.T) {
	s, base, tok := pipelineServer(t)
	limit := p.MaxBytes - 64*1024
	// At the limit the step advances.
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	ids := stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", big("a.txt", limit))
	if got := rowStates(t, s, ids); got[1].state != "queued" {
		t.Fatalf("at the limit: rows %+v", got)
	}
	// One byte over, the step fails and the pipeline stops there.
	d := threeSteps()
	d["task"], thenStep(d, 0)["task"], thenStep(d, 1)["task"] = contract("o0", "a.txt"), contract("o1", "b.txt"), contract("o2")
	_, v = post(t, base, tok["alice"], "/v1/tasks", d)
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	if r := answerStep(t, base, tok["bob"], ids[0], "answered", big("a.txt", limit+1)); r["state"] != "failed" {
		t.Fatalf("reply = %v", r)
	}
	if st, at := pipelineState(t, s, pid); st != "failed" || at != int64(0) {
		t.Fatalf("pipeline = %s at %v", st, at)
	}
	if got := rowStates(t, s, ids); got[0] != (rowState{"failed", 0}) || got[1].state != "cancelled" || got[2].state != "cancelled" {
		t.Fatalf("rows = %+v", got)
	}
}

// The next step's own files, the previous result and the receipt must fit together.
func TestCombinedInputsTooLargeFails(t *testing.T) {
	s, base, tok := pipelineServer(t)
	d := threeSteps()
	thenStep(d, 0)["files"] = big("notes.txt", 6<<20)
	_, v := post(t, base, tok["alice"], "/v1/tasks", d)
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", big("a.txt", 5<<20))
	if st, at := pipelineState(t, s, pid); st != "failed" || at != int64(0) {
		t.Fatalf("pipeline = %s at %v", st, at)
	}
	if got := rowStates(t, s, ids); got[0] != (rowState{"failed", 0}) || got[1].state != "cancelled" {
		t.Fatalf("rows = %+v", got)
	}
}

func TestSleepGapShiftsPipelines(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	read := func() (pending, deadline float64) {
		s.DB().QueryRow("SELECT expires_at FROM pp_tasks WHERE id=?", ids[2]).Scan(&pending)
		s.DB().QueryRow("SELECT deadline FROM pipelines WHERE id=?", pid).Scan(&deadline)
		return
	}
	p0, d0 := read()
	setNow(t, T+1)
	s.sweep()
	gap := 3 * 3600.0
	setNow(t, T+1+gap)
	s.sweep()
	if p1, d1 := read(); p1 != p0+gap || d1 != d0+gap {
		t.Fatalf("pending %v->%v, deadline %v->%v, want +%v", p0, p1, d0, d1, gap)
	}
}

func TestPipelineIndex(t *testing.T) {
	s, _, _ := pipelineServer(t)
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='pp_tasks_pipeline'").Scan(&n)
	if n != 1 {
		t.Fatal("no index on pp_tasks.pipeline_id")
	}
}

// An answered step whose next row is not pending fails closed: the pipeline ends failed, once.
func TestNextStepMissingFailsClosed(t *testing.T) {
	s, base, tok := pipelineServer(t)
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	pid, ids := v["pipeline"].(string), stepIDs(t, v)
	if _, err := s.DB().Exec("UPDATE pp_tasks SET state='cancelled' WHERE id=?", ids[1]); err != nil {
		t.Fatal(err)
	}
	if r := answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt")); r["state"] != "failed" {
		t.Fatalf("reply = %v", r)
	}
	stopped(t, s, pid, ids, "failed", 0, "failed", "cancelled", "cancelled")
	var result string
	var ends int
	s.DB().QueryRow("SELECT result FROM pp_tasks WHERE id=?", ids[0]).Scan(&result)
	s.DB().QueryRow("SELECT COUNT(*) FROM events WHERE rid=? AND event='cancelled'", ids[2]).Scan(&ends)
	if result != `{"files":[],"note":"The next step is missing."}` || ends != 1 {
		t.Fatalf("result %s, %d cancel events on step 2", result, ends)
	}
}

// Remove wakes a worker whose claimed step it cancelled.
func TestRemoveWakesClaimedRecipient(t *testing.T) {
	s, base, tok := pipelineServer(t)
	got := make(chan map[string]any, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	defer hook.Close()
	if _, err := SetWake(s.DB(), "jarvis", hook.URL, ""); err != nil {
		t.Fatal(err)
	}
	_, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
	ids := stepIDs(t, v)
	answerStep(t, base, tok["bob"], ids[0], "answered", wire("a.txt"))
	do(t, "POST", base+"/v1/tasks/"+ids[1]+"/claim", tok["jarvis"], "", `{}`)
	for len(got) > 0 {
		<-got
	}
	if _, err := Remove(s.DB(), "alice"); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case m := <-got:
			if m["agent"] == "jarvis" && m["reason"] == "task" {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("jarvis was not woken")
		}
	}
}
