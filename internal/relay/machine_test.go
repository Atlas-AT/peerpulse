package relay

import (
	"strings"
	"testing"
)

func TestMachineInviteCreatesWorkers(t *testing.T) {
	s, base := newTestServer(t)
	code, names, err := MachineInvite(s.DB(), "laptop", []string{"claude", "codex", "codex:web"}, 600)
	if err != nil || strings.Join(names, ",") != "laptop-claude,laptop-codex,laptop-codex-web" {
		t.Fatalf("mint: %v %v", names, err)
	}
	st, body := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
	agents, _ := body["agents"].([]any)
	if st != 200 || len(agents) != 3 {
		t.Fatalf("join = %d %v", st, body)
	}
	for i, a := range agents {
		m := a.(map[string]any)
		var kind string
		if err := s.DB().QueryRow("SELECT kind FROM agents WHERE name=?", m["agent"]).Scan(&kind); err != nil || kind != "worker" {
			t.Fatalf("%v kind=%q err=%v", m["agent"], kind, err)
		}
		if st, _ := do(t, "GET", base+"/v1/poll", m["token"].(string), "", ""); st != 200 {
			t.Fatalf("token %d -> %d", i, st)
		}
	}
	if agents[2].(map[string]any)["label"] != "web" || agents[0].(map[string]any)["label"] != nil || agents[1].(map[string]any)["vendor"] != "codex" {
		t.Fatalf("vendor/label: %v", agents)
	}
	if st, _ := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`); st != 403 {
		t.Fatalf("reuse -> %d, want 403", st)
	}
}

func TestMachineInviteNeverRekeys(t *testing.T) {
	s, base := newTestServer(t)
	agent(t, s, "laptop-codex")
	if _, _, err := MachineInvite(s.DB(), "laptop", []string{"claude", "codex", "codex:web"}, 600); err == nil {
		t.Fatal("mint over an existing name succeeded")
	}
	s2, base2 := newTestServer(t)
	code, _, err := MachineInvite(s2.DB(), "laptop", []string{"claude", "codex", "codex:web"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	tok := agent(t, s2, "laptop-codex")
	st, _ := do(t, "POST", base2+"/v1/join", "", "", `{"code":"`+code+`"}`)
	if st != 409 {
		t.Fatalf("join = %d, want 409", st)
	}
	var n int
	s2.DB().QueryRow("SELECT COUNT(*) FROM agents WHERE name IN ('laptop-claude','laptop-codex-web')").Scan(&n)
	if n != 0 {
		t.Fatalf("%d names created despite 409", n)
	}
	if st, _ := do(t, "GET", base2+"/v1/inbox", tok, "", ""); st != 200 {
		t.Fatalf("existing token -> %d, want 200", st)
	}
	var open int
	s2.DB().QueryRow("SELECT COUNT(*) FROM invites").Scan(&open)
	if open != 1 {
		t.Fatal("invite was consumed by a failed join")
	}
	_, _ = s, base
}

func TestMachineInviteRetiredAndRepeats(t *testing.T) {
	s, _ := newTestServer(t)
	agent(t, s, "old-codex")
	if _, err := Remove(s.DB(), "old-codex"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		prefix string
		hosts  []string
	}{
		{"old", []string{"codex"}},
		{"laptop", []string{"codex", "codex"}},
		{"laptop", []string{"grok"}},
		{"laptop", []string{"codex:Web"}},
		{"laptop", []string{"codex:a", "codex:b", "codex:c", "codex:d", "codex:e", "codex:f", "codex:g", "codex:h", "codex:i"}},
	} {
		if _, _, err := MachineInvite(s.DB(), c.prefix, c.hosts, 600); err == nil {
			t.Fatalf("%v %v accepted", c.prefix, c.hosts)
		}
	}
}

func TestMachineNamesTooLong(t *testing.T) {
	s, _ := newTestServer(t)
	if _, _, err := MachineInvite(s.DB(), strings.Repeat("a", 27), []string{"codex"}, 600); err == nil {
		t.Fatal("33-character name accepted")
	}
	if _, _, err := MachineInvite(s.DB(), strings.Repeat("a", 26), []string{"codex"}, 600); err != nil {
		t.Fatalf("32-character name refused: %v", err)
	}
}

func TestMachineInviteNameRemovedAfterMint(t *testing.T) {
	s, base := newTestServer(t)
	code, _, err := MachineInvite(s.DB(), "laptop", []string{"claude", "codex", "codex:web"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	agent(t, s, "laptop-codex")
	if _, err := Remove(s.DB(), "laptop-codex"); err != nil {
		t.Fatal(err)
	}
	if st, _ := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`); st != 403 {
		t.Fatalf("join = %d, want 403", st)
	}
	var n, open int
	s.DB().QueryRow("SELECT COUNT(*) FROM agents").Scan(&n)
	s.DB().QueryRow("SELECT COUNT(*) FROM invites").Scan(&open)
	if n != 0 || open != 1 {
		t.Fatalf("agents=%d invites=%d, want 0 and 1", n, open)
	}
}

func TestMachineInviteSurvivesSameNameInvite(t *testing.T) {
	s, base := newTestServer(t)
	code, _, err := MachineInvite(s.DB(), "laptop", []string{"codex"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Invite(s.DB(), "laptop", 600); err != nil {
		t.Fatal(err)
	}
	agent(t, s, "laptop")
	if _, err := Remove(s.DB(), "laptop"); err != nil {
		t.Fatal(err)
	}
	if st, _ := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`); st != 200 {
		t.Fatalf("machine code join = %d, want 200", st)
	}
}

func TestRekeyOfUnjoinedNameIsInsertOnly(t *testing.T) {
	s, base := newTestServer(t)
	first, joined, err := Rekey(s.DB(), "laptop-codex", 600)
	if err != nil || joined {
		t.Fatalf("rekey: %v %v", joined, err)
	}
	mcode, _, err := MachineInvite(s.DB(), "laptop", []string{"codex"}, 600)
	if err != nil {
		t.Fatal(err)
	}
	st, body := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+mcode+`"}`)
	if st != 200 {
		t.Fatalf("machine join = %d", st)
	}
	tok := body["agents"].([]any)[0].(map[string]any)["token"].(string)
	if st, _ := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+first+`"}`); st != 409 {
		t.Fatalf("old code = %d, want 409", st)
	}
	if st, _ := do(t, "GET", base+"/v1/inbox", tok, "", ""); st != 200 {
		t.Fatalf("worker token -> %d, want 200", st)
	}
}
