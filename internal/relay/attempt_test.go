package relay

import (
	"path/filepath"
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// lapsed sends one task to bob, claims it, lets the lease lapse and re-claims it (attempt 1).
func lapsed(t *testing.T) (s *Server, base, rid, bob string) {
	t.Helper()
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, rid, bob = claimedTask(t)
	// Steps under the sleep threshold, so the clock gap is not mistaken for a sleeping relay.
	for _, at := range []float64{300, 600, 900, 1200, 1500, 1800, 1900} {
		setNow(t, T+at)
		s.sweep()
	}
	if _, _, state := times(t, s, rid); state != "queued" {
		t.Fatalf("state after lapse = %s, want queued", state)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`); code != 200 || v["attempt"] != float64(1) {
		t.Fatalf("re-claim -> %d %v", code, v)
	}
	return
}

func TestStaleAttemptRejected(t *testing.T) {
	s, base, rid, bob := lapsed(t)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"x","files":[],"attempt":0}`); code != 409 ||
		v["error"] != "This attempt is stale; the task was handed out again." {
		t.Fatalf("stale reply -> %d %v", code, v)
	}
	if _, _, state := times(t, s, rid); state != "claimed" {
		t.Fatalf("state after stale reply = %s, want claimed", state)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"x","files":[],"attempt":1}`); code != 200 || v["reused"] != nil {
		t.Fatalf("current reply -> %d %v", code, v)
	}
}

func TestProgressChecksAttempt(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	lease0, _, _ := times(t, s, rid)
	same := snapshot(t, s, rid)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", bob, "", `{"note":"n","attempt":3}`); code != 409 ||
		v["error"] != "This attempt is stale; the task was handed out again." {
		t.Fatalf("wrong attempt -> %d %v", code, v)
	}
	same()
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", bob, "", `{"note":"n","attempt":"0"}`); code != 400 {
		t.Fatalf("non-integer attempt -> %d %v", code, v)
	}
	setNow(t, float64(time.Now().Unix())+60)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", bob, "", `{"note":"n","attempt":0}`); code != 200 {
		t.Fatalf("right attempt -> %d %v", code, v)
	}
	if lease, _, _ := times(t, s, rid); lease <= lease0 {
		t.Fatalf("lease_until did not advance: %v -> %v", lease0, lease)
	}
}

// Nobody re-claims a task they already hold: a second run of the same agent (a primary wake
// and a fallback both firing) must not do the work twice. The lease lapse requeues it.
func TestNoReclaimWhileClaimed(t *testing.T) {
	for _, kind := range []string{"worker", "agent"} {
		s, base, rid, bob := claimedTask(t)
		if _, err := s.DB().Exec("UPDATE agents SET kind=? WHERE name='bob'", kind); err != nil {
			t.Fatal(err)
		}
		same := snapshot(t, s, rid)
		code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`)
		if code != 409 || v["error"] != "Task is already claimed. Skip it, unless you hold the claim: then post progress to keep it." {
			t.Fatalf("%s re-claim -> %d %v", kind, code, v)
		}
		same()
	}
}

func TestWorkerMustSendAttempt(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	if _, err := s.DB().Exec("UPDATE agents SET kind='worker' WHERE name='bob'"); err != nil {
		t.Fatal(err)
	}
	lease0, _, _ := times(t, s, rid)
	for _, c := range []struct{ op, body string }{
		{"progress", `{"note":"n"}`},
		{"reply", `{"note":"x","files":[]}`},
	} {
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/"+c.op, bob, "", c.body); code != 409 ||
			v["error"] != "Workers must send the current attempt." {
			t.Fatalf("%s without attempt -> %d %v", c.op, code, v)
		}
	}
	lease, _, state := times(t, s, rid)
	var progress *string
	s.DB().QueryRow("SELECT progress FROM pp_tasks WHERE id=?", rid).Scan(&progress)
	if state != "claimed" || lease != lease0 || progress != nil {
		t.Fatalf("task changed: state=%s lease %v->%v progress=%v", state, lease0, lease, progress)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"x","files":[],"attempt":0}`); code != 200 {
		t.Fatalf("reply with attempt -> %d %v", code, v)
	}
}

func TestLegacyClientUnchanged(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", bob, "", `{"note":"n"}`); code != 200 {
		t.Fatalf("progress -> %d %v", code, v)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"done","files":[]}`); code != 200 || v["state"] != "answered" {
		t.Fatalf("reply -> %d %v", code, v)
	}
	if _, _, state := times(t, s, rid); state != "answered" {
		t.Fatalf("state = %s", state)
	}
}

func TestAddColumnIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	for i := 0; i < 2; i++ {
		db, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	db, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name='kind'").Scan(&n)
	if n != 1 {
		t.Fatalf("kind columns = %d, want 1", n)
	}
}

// unchanged fails the test if the task's lease or progress differ from the snapshot.
func snapshot(t *testing.T, s *Server, rid string) func() {
	t.Helper()
	read := func() (float64, string, string) {
		lease, _, state := times(t, s, rid)
		var progress *string
		s.DB().QueryRow("SELECT progress FROM pp_tasks WHERE id=?", rid).Scan(&progress)
		p := "<nil>"
		if progress != nil {
			p = *progress
		}
		return lease, p, state
	}
	l0, p0, s0 := read()
	return func() {
		t.Helper()
		if l, p, st := read(); l != l0 || p != p0 || st != s0 {
			t.Fatalf("task changed: lease %v->%v progress %q->%q state %s->%s", l0, l, p0, p, s0, st)
		}
	}
}

func TestAnswerRequeueBumpsAttempt(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	if _, err := s.DB().Exec("UPDATE agents SET kind='worker' WHERE name='bob'"); err != nil {
		t.Fatal(err)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"q?","files":[],"status":"needs_input","attempt":0}`); code != 200 {
		t.Fatalf("needs_input -> %d %v", code, v)
	}
	tok := newToken()
	if _, err := s.DB().Exec("UPDATE agents SET token_sha256=? WHERE name='alice'", p.TokenDigest(tok)); err != nil {
		t.Fatal(err)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/answer", tok, "", `{"answer":"yes"}`); code != 200 {
		t.Fatalf("answer -> %d %v", code, v)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`); code != 200 || v["attempt"] != float64(1) {
		t.Fatalf("re-claim -> %d %v", code, v)
	}
	same := snapshot(t, s, rid)
	for _, op := range []struct{ name, body string }{
		{"progress", `{"note":"n","attempt":0}`},
		{"reply", `{"note":"x","files":[],"attempt":0}`},
	} {
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/"+op.name, bob, "", op.body); code != 409 ||
			v["error"] != "This attempt is stale; the task was handed out again." {
			t.Fatalf("stale %s -> %d %v", op.name, code, v)
		}
		same()
	}
}
