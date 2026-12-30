package relay

import (
	"testing"
)

func TestSweepRollsBackOnWriteError(t *testing.T) {
	s, base, a, _ := claimedTask(t)
	code, err := Invite(s.DB(), "zed", 600)
	if err != nil {
		t.Fatal(err)
	}
	_, v := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
	zed, _ := v["token"].(string)
	_, v = do(t, "POST", base+"/v1/tasks", zed, "", `{"to":"bob","files":[],"task":{"task_id":"t2","scope":"s","allowed":["a"],"not_allowed":["b"],"expected_files":[]}}`)
	b, _ := v["id"].(string)
	db := s.DB()
	for _, q := range []string{
		"UPDATE pp_tasks SET lease_until=1 WHERE id='" + a + "'",
		"UPDATE pp_tasks SET expires_at=1 WHERE id='" + b + "'",
		"INSERT INTO meta(key,value) VALUES('last_sweep',5) ON CONFLICT(key) DO UPDATE SET value=5",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// last_sweep=5 would look like a long sleep; keep the gap small by anchoring the clock near it.
	setNow(t, 10)
	if _, err := db.Exec("CREATE TRIGGER boom BEFORE UPDATE OF state ON pp_tasks WHEN NEW.state='expired' BEGIN SELECT RAISE(ABORT,'boom'); END"); err != nil {
		t.Fatal(err)
	}
	attempt := func() (n int) {
		db.QueryRow("SELECT attempt FROM pp_tasks WHERE id=?", a).Scan(&n)
		return
	}
	a0 := attempt()
	s.sweep()
	var last float64
	db.QueryRow("SELECT value FROM meta WHERE key='last_sweep'").Scan(&last)
	var n int
	db.QueryRow("SELECT COUNT(*) FROM events WHERE event='lease_expired'").Scan(&n)
	if _, _, state := times(t, s, a); state != "claimed" || attempt() != a0 || last != 5 || n != 0 {
		t.Fatalf("failed sweep leaked: state=%s attempt=%d last_sweep=%v lease_expired events=%d", state, attempt(), last, n)
	}
	if _, err := db.Exec("DROP TRIGGER boom"); err != nil {
		t.Fatal(err)
	}
	s.sweep()
	if _, _, state := times(t, s, a); state != "queued" || attempt() != a0+1 {
		t.Fatalf("A after clean sweep: state=%s attempt=%d", state, attempt())
	}
	if _, _, state := times(t, s, b); state != "expired" {
		t.Fatalf("B state = %s, want expired", state)
	}
}
