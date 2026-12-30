package relay

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// movableClock swaps now before any server starts (the sweepers read it concurrently);
// the returned atomic holds a fixed time, or 0 for the live clock.
func movableClock(t *testing.T) *atomic.Uint64 {
	t.Helper()
	var fixed atomic.Uint64
	old := now
	t.Cleanup(func() { now = old })
	now = func() float64 {
		if v := fixed.Load(); v != 0 {
			return math.Float64frombits(v)
		}
		return old()
	}
	return &fixed
}

func capServer(t *testing.T, o Options) (*Server, string, map[string]string) {
	t.Helper()
	o.SweepEvery = time.Minute
	s, base := newTestServer(t, o)
	tok := map[string]string{}
	for _, name := range []string{"alice", "bob", "jarvis", "kitt"} {
		tok[name] = agent(t, s, name)
	}
	return s, base, tok
}

func plain(to, id string) map[string]any {
	return map[string]any{"to": to, "task": contract(id), "files": []any{}}
}

func refused(t *testing.T, code int, v map[string]any, want string) {
	t.Helper()
	if msg, _ := v["error"].(string); code != 429 || !strings.Contains(msg, want) {
		t.Fatalf("-> %d %v, want 429 containing %q", code, v, want)
	}
}

func TestContainmentDefaults(t *testing.T) {
	var o Options
	o.defaults()
	if o.MaxRate != 120 || o.MaxOpen != 1000 || o.MaxQueue != 1000 {
		t.Fatalf("defaults = %d %d %d", o.MaxRate, o.MaxOpen, o.MaxQueue)
	}
}

func TestSendRateCapPerSender(t *testing.T) {
	clock := movableClock(t)
	s, base, tok := capServer(t, Options{MaxRate: 4, Public: true})
	t0 := now()
	clock.Store(math.Float64bits(t0))
	// A three-step pipeline counts as three new tasks.
	if code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps()); code != 200 {
		t.Fatalf("pipeline -> %d %v", code, v)
	}
	// Two more would make five: refused whole, nothing created.
	two := map[string]any{"to": "bob", "task": contract("u0", "a.txt"), "files": []any{},
		"then": []any{plain("kitt", "u1")}}
	code, v := post(t, base, tok["alice"], "/v1/tasks", two)
	refused(t, code, v, "at most 4 new tasks a minute")
	var pipelines int
	s.DB().QueryRow("SELECT COUNT(*) FROM pipelines").Scan(&pipelines)
	if n := rowCount(t, s); n != 3 || pipelines != 1 {
		t.Fatalf("%d rows, %d pipelines after refusal", n, pipelines)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("bob", "n1")); code != 200 {
		t.Fatalf("fourth task -> %d %v", code, v)
	}
	code, v = post(t, base, tok["alice"], "/v1/tasks", plain("bob", "n2"))
	refused(t, code, v, "at most 4 new tasks a minute")
	// Re-sending an existing task is not new work.
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("bob", "n1")); code != 200 || v["reused"] != true {
		t.Fatalf("replay -> %d %v", code, v)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps()); code != 200 || v["reused"] != true {
		t.Fatalf("pipeline replay -> %d %v", code, v)
	}
	// Per sender: another agent is not affected.
	if code, v := post(t, base, tok["jarvis"], "/v1/tasks", plain("bob", "j1")); code != 200 {
		t.Fatalf("other sender -> %d %v", code, v)
	}
	clock.Store(math.Float64bits(t0 + 61))
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("bob", "n2")); code != 200 {
		t.Fatalf("a minute later -> %d %v", code, v)
	}
}

func TestSendOpenWorkCapPerSender(t *testing.T) {
	s, base, tok := capServer(t, Options{MaxOpen: 2})
	post(t, base, tok["alice"], "/v1/tasks", plain("bob", "o1"))
	post(t, base, tok["alice"], "/v1/tasks", plain("jarvis", "o2"))
	code, v := post(t, base, tok["alice"], "/v1/tasks", plain("kitt", "o3"))
	refused(t, code, v, "at most 2 open tasks")
	if n := rowCount(t, s); n != 2 {
		t.Fatalf("%d rows after refusal", n)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("bob", "o1")); code != 200 || v["reused"] != true {
		t.Fatalf("replay at the cap -> %d %v", code, v)
	}
	if code, v := post(t, base, tok["bob"], "/v1/tasks", plain("kitt", "f1")); code != 200 {
		t.Fatalf("other sender -> %d %v", code, v)
	}
	// Finished work no longer counts.
	if _, err := s.DB().Exec("UPDATE pp_tasks SET state='done' WHERE sender='alice' AND task_id='o1'"); err != nil {
		t.Fatal(err)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("kitt", "o3")); code != 200 {
		t.Fatalf("after one finished -> %d %v", code, v)
	}
}

func TestRecipientQueueCap(t *testing.T) {
	s, base, tok := capServer(t, Options{MaxQueue: 2})
	post(t, base, tok["alice"], "/v1/tasks", plain("bob", "q1"))
	post(t, base, tok["jarvis"], "/v1/tasks", plain("bob", "q2"))
	code, v := post(t, base, tok["kitt"], "/v1/tasks", plain("bob", "q3"))
	refused(t, code, v, "bob already has 2 queued tasks")
	if n := rowCount(t, s); n != 2 {
		t.Fatalf("%d rows after refusal", n)
	}
	if code, v := post(t, base, tok["kitt"], "/v1/tasks", plain("jarvis", "q3")); code != 200 {
		t.Fatalf("other recipient -> %d %v", code, v)
	}
	// A claimed task has left the queue.
	if _, err := s.DB().Exec("UPDATE pp_tasks SET state='claimed', claimed_at=1, lease_until=1e12 WHERE task_id='q1'"); err != nil {
		t.Fatal(err)
	}
	if code, v := post(t, base, tok["kitt"], "/v1/tasks", plain("bob", "q4")); code != 200 {
		t.Fatalf("after a claim -> %d %v", code, v)
	}
}

func TestDoctorAdvertisesFeaturesAndLimits(t *testing.T) {
	s, base := newTestServer(t, Options{MaxRate: 7, MaxAttempts: 5})
	tok := agent(t, s, "alice")
	code, got := do(t, "GET", base+"/v1/doctor", tok, "", "")
	want := `["leases","progress","needs_input","cancel","expiry","poll","replies","groups","history","webhook-wake","pipelines","attempt-fencing","wake-subscribe"]`
	if code != 200 || js(got["features"]) != want {
		t.Fatalf("features -> %d %s", code, js(got["features"]))
	}
	limits := `{"max_attempts":5,"max_expiry_seconds":604800,"max_open_tasks_per_sender":1000,"max_queued_per_recipient":1000,"max_tasks_per_minute":7,"min_expiry_seconds":60}`
	if js(got["limits"]) != limits || got["mode"] != nil || got["protocol"] != float64(1) || got["agent"] != "alice" || got["wake"] != "manual" {
		t.Fatalf("doctor = %v", got)
	}
}

func TestSendExpiryBounds(t *testing.T) {
	_, base, tok := capServer(t, Options{})
	for i, c := range []struct {
		in   int
		code int
	}{{59, 400}, {60, 200}, {604800, 200}, {604801, 400}} {
		d := plain("bob", "e"+string(rune('0'+i)))
		d["expires_in"] = c.in
		if code, v := post(t, base, tok["alice"], "/v1/tasks", d); code != c.code {
			t.Errorf("expires_in %d -> %d %v, want %d", c.in, code, v, c.code)
		}
	}
}

// A pipeline's waiting steps are open work too, or one sender could hold 8x the cap in pending steps.
func TestOpenWorkCountsPendingPipelineSteps(t *testing.T) {
	s, base, tok := capServer(t, Options{MaxOpen: 4})
	if code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps()); code != 200 {
		t.Fatalf("pipeline -> %d %v", code, v)
	}
	two := map[string]any{"to": "bob", "task": contract("w0", "a.txt"), "files": []any{},
		"then": []any{plain("kitt", "w1")}}
	code, v := post(t, base, tok["alice"], "/v1/tasks", two)
	refused(t, code, v, "at most 4 open tasks")
	if n := rowCount(t, s); n != 3 {
		t.Fatalf("%d rows after refusal", n)
	}
	if code, v := post(t, base, tok["alice"], "/v1/tasks", plain("bob", "w2")); code != 200 {
		t.Fatalf("fourth open task -> %d %v", code, v)
	}
}

// A send larger than a cap can never pass, so it is a permanent 400, not a 429 that an outbox
// would keep retrying ahead of everything queued behind it.
func TestSendLargerThanACapIsPermanent(t *testing.T) {
	for _, o := range []Options{{MaxRate: 2}, {MaxOpen: 2}} {
		s, base, tok := capServer(t, o)
		code, v := post(t, base, tok["alice"], "/v1/tasks", threeSteps())
		if code != 400 || !strings.Contains(v["error"].(string), "can never be sent") {
			t.Fatalf("%+v: -> %d %v, want 400", o, code, v)
		}
		if n := rowCount(t, s); n != 0 {
			t.Fatalf("%+v: %d rows", o, n)
		}
	}
}

// Simultaneous sends cannot slip past a cap: the count and the insert share one serialized
// transaction, so exactly the cap succeeds.
func TestCapsHoldUnderSimultaneousSends(t *testing.T) {
	for _, tc := range []struct {
		o    Options
		want string
	}{{Options{MaxRate: 5}, "new tasks a minute"}, {Options{MaxOpen: 5}, "open tasks"}, {Options{MaxQueue: 5}, "queued tasks"}} {
		s, base, tok := capServer(t, tc.o)
		var wg sync.WaitGroup
		codes := make([]int, 24)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i], _ = post(t, base, tok["alice"], "/v1/tasks", plain("bob", "c"+strconv.Itoa(i)))
			}()
		}
		wg.Wait()
		ok := 0
		for _, c := range codes {
			if c == 200 {
				ok++
			} else if c != 429 {
				t.Fatalf("%s: unexpected %d", tc.want, c)
			}
		}
		if n := rowCount(t, s); ok != 5 || n != 5 {
			t.Fatalf("%s: %d accepted, %d rows; want 5", tc.want, ok, n)
		}
	}
}
