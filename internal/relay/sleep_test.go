package relay

import (
	"database/sql"
	"math"
	"testing"
	"time"
)

// setNow replaces the clock for one test and restores it afterwards.
func setNow(t *testing.T, at float64) {
	t.Helper()
	old := now
	now = func() float64 { return at }
	t.Cleanup(func() { now = old })
}

// claimedTask joins alice and bob, sends one task and claims it. SweepEvery is long enough (threshold 10m)
// so the background sweeper never runs during a test.
func claimedTask(t *testing.T) (s *Server, base, rid, bob string) {
	t.Helper()
	s, base = newTestServer(t, Options{SweepEvery: time.Minute})
	tokens := map[string]string{}
	for _, name := range []string{"alice", "bob"} {
		code, err := Invite(s.DB(), name, 600)
		if err != nil {
			t.Fatal(err)
		}
		_, v := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
		tokens[name], _ = v["token"].(string)
	}
	body := `{"to":"bob","files":[],"task":{"task_id":"t1","scope":"s","allowed":["a"],"not_allowed":["b"],"expected_files":[]}}`
	code, v := do(t, "POST", base+"/v1/tasks", tokens["alice"], "", body)
	if code != 200 && code != 201 {
		t.Fatalf("send -> %d %v", code, v)
	}
	rid, _ = v["id"].(string)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", tokens["bob"], "", `{}`); code != 200 {
		t.Fatalf("claim -> %d %v", code, v)
	}
	return s, base, rid, tokens["bob"]
}

func times(t *testing.T, s *Server, rid string) (lease, expires float64, state string) {
	t.Helper()
	var l sql.NullFloat64
	if err := s.DB().QueryRow("SELECT lease_until, expires_at, state FROM pp_tasks WHERE id=?", rid).Scan(&l, &expires, &state); err != nil {
		t.Fatal(err)
	}
	return l.Float64, expires, state
}

func TestSleepGapExtendsLeasesAndExpiry(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, rid, bob := claimedTask(t)
	lease0, expires0, _ := times(t, s, rid)
	setNow(t, T+1)
	s.sweep()
	setNow(t, T+3*3600)
	s.sweep()
	lease, expires, state := times(t, s, rid)
	if state != "claimed" {
		t.Fatalf("state after sleep = %s, want claimed", state)
	}
	// The gap is measured from the sweep at T+1, so it is 3h minus one second.
	want := 3*3600.0 - 1
	if math.Abs(lease-lease0-want) > 1 || math.Abs(expires-expires0-want) > 1 {
		t.Fatalf("lease grew %v, expiry grew %v, want about %v", lease-lease0, expires-expires0, want)
	}
	var detail string
	if err := s.DB().QueryRow("SELECT detail FROM events WHERE event='relay_resumed'").Scan(&detail); err != nil || detail != `{"gap_seconds":10799}` {
		t.Fatalf("relay_resumed event = %q, %v", detail, err)
	}
	reply := `{"note":"done","files":[]}`
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", reply); code != 200 {
		t.Fatalf("reply after sleep -> %d %v", code, v)
	}
}

func TestSmallOrNegativeGapChangesNothing(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, _, rid, _ := claimedTask(t)
	lease0, expires0, _ := times(t, s, rid)
	for _, at := range []float64{T + 1, T + 6, T - 3600 + 6} {
		setNow(t, at)
		s.sweep()
		if lease, expires, state := times(t, s, rid); lease != lease0 || expires != expires0 || state != "claimed" {
			t.Fatalf("at %v: lease %v expires %v state %s changed", at, lease, expires, state)
		}
	}
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM events WHERE event='relay_resumed'").Scan(&n)
	if n != 0 {
		t.Fatalf("%d relay_resumed events, want none", n)
	}
}

func TestInvitesStillExpireAcrossGap(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base := newTestServer(t, Options{SweepEvery: time.Minute})
	code, err := Invite(s.DB(), "alice", 600)
	if err != nil {
		t.Fatal(err)
	}
	setNow(t, T+1)
	s.sweep()
	setNow(t, T+3*3600)
	s.sweep()
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM invites").Scan(&n)
	if n != 0 {
		t.Fatal("invite survived the gap")
	}
	if status, _ := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`); status != 403 {
		t.Fatalf("join with expired invite -> %d, want 403", status)
	}
}
