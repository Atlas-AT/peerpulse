package relay

import (
	"testing"
	"time"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

func makeWorker(t *testing.T, s *Server) {
	t.Helper()
	if _, err := s.DB().Exec("UPDATE agents SET kind='worker' WHERE name='bob'"); err != nil {
		t.Fatal(err)
	}
}

// lapseFrom steps the clock past the lease in small steps and returns the new clock.
func lapseFrom(t *testing.T, s *Server, from float64) float64 {
	t.Helper()
	at := from
	for i := 0; i < 8; i++ {
		at += 300
		setNow(t, at)
		s.sweep()
	}
	return at
}

func attemptOf(t *testing.T, s *Server, rid string) (state string, attempt int) {
	t.Helper()
	if err := s.DB().QueryRow("SELECT state, attempt FROM pp_tasks WHERE id=?", rid).Scan(&state, &attempt); err != nil {
		t.Fatal(err)
	}
	return
}

func TestCancelClaimedTellsWorker(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	makeWorker(t, s)
	alice := newToken()
	s.DB().Exec("UPDATE agents SET token_sha256=? WHERE name='alice'", p.TokenDigest(alice))
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/cancel", alice, "", `{}`); code != 200 || v["state"] != "cancelled" {
		t.Fatalf("cancel -> %d %v", code, v)
	}
	if lease, _, _ := times(t, s, rid); lease != 0 {
		t.Fatalf("lease_until = %v after cancel", lease)
	}
	// A stale attempt still learns of the cancel.
	for _, body := range []string{`{"note":"n","attempt":0}`, `{"note":"n","attempt":9}`} {
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/progress", bob, "", body); code != 409 ||
			v["state"] != "cancelled" || v["error"] != "The sender cancelled this task." {
			t.Fatalf("progress -> %d %v", code, v)
		}
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"x","files":[],"attempt":0}`); code != 409 {
		t.Fatalf("reply -> %d %v", code, v)
	}
	if _, _, state := times(t, s, rid); state != "cancelled" {
		t.Fatalf("state = %s", state)
	}
	var n int
	s.DB().QueryRow("SELECT COUNT(*) FROM events WHERE event='cancelled_claimed'").Scan(&n)
	if n != 1 {
		t.Fatalf("cancelled_claimed events = %d", n)
	}
}

func TestReleaseRequeuesOnce(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	makeWorker(t, s)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{}`); code != 409 {
		t.Fatalf("release without attempt -> %d %v", code, v)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":0}`); code != 200 {
		t.Fatalf("release -> %d %v", code, v)
	}
	if state, attempt := attemptOf(t, s, rid); state != "queued" || attempt != 1 {
		t.Fatalf("after release: %s attempt %d", state, attempt)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":0}`); code != 409 ||
		v["error"] != "This attempt is stale; the task was handed out again." {
		t.Fatalf("replayed release -> %d %v", code, v)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":1,"x":1}`); code != 409 && code != 400 {
		t.Fatalf("release of a queued task -> %d %v", code, v)
	}
}

func TestReleaseOnlyWorkers(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	same := snapshot(t, s, rid)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":0}`); code != 403 {
		t.Fatalf("agent release -> %d %v", code, v)
	}
	same()
}

func TestMaxAttemptsFails(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, rid, bob := claimedTask(t)
	s.opts.MaxAttempts = 2
	at := lapseFrom(t, s, T)
	if state, attempt := attemptOf(t, s, rid); state != "queued" || attempt != 1 {
		t.Fatalf("after first lapse: %s attempt %d", state, attempt)
	}
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`); code != 200 {
		t.Fatalf("re-claim -> %d %v", code, v)
	}
	lapseFrom(t, s, at)
	if state, _ := attemptOf(t, s, rid); state != "failed" {
		t.Fatalf("after second lapse: %s, want failed", state)
	}
	var status, result string
	var seen int
	s.DB().QueryRow("SELECT reply_status, result, reply_seen FROM pp_tasks WHERE id=?", rid).Scan(&status, &result, &seen)
	if status != "failed" || seen != 0 || result != `{"files":[],"note":"The task was handed out 2 times without a reply."}` {
		t.Fatalf("reply_status %q reply_seen %d result %s", status, seen, result)
	}
}

func TestReleaseCountsTowardMax(t *testing.T) {
	s, base, rid, bob := claimedTask(t)
	makeWorker(t, s)
	s.opts.MaxAttempts = 2
	do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":0}`)
	do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`)
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/release", bob, "", `{"attempt":1}`); code != 200 {
		t.Fatalf("release -> %d %v", code, v)
	}
	if state, _ := attemptOf(t, s, rid); state != "failed" {
		t.Fatalf("state = %s, want failed", state)
	}
}

func TestAnswersDoNotCountAsLapses(t *testing.T) {
	T := float64(time.Now().Unix())
	setNow(t, T)
	s, base, rid, bob := claimedTask(t)
	makeWorker(t, s)
	alice := newToken()
	s.DB().Exec("UPDATE agents SET token_sha256=? WHERE name='alice'", p.TokenDigest(alice))
	for i := 0; i < 2; i++ {
		body := `{"note":"q?","files":[],"status":"needs_input","attempt":` + string(rune('0'+i)) + `}`
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", body); code != 200 {
			t.Fatalf("needs_input -> %d %v", code, v)
		}
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/answer", alice, "", `{"answer":"yes"}`); code != 200 {
			t.Fatalf("answer -> %d %v", code, v)
		}
		if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/claim", bob, "", `{}`); code != 200 {
			t.Fatalf("claim -> %d %v", code, v)
		}
	}
	lapseFrom(t, s, T)
	if state, attempt := attemptOf(t, s, rid); state != "queued" || attempt != 3 {
		t.Fatalf("after one lapse: %s attempt %d, want queued attempt 3", state, attempt)
	}
}
