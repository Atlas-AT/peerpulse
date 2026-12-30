package relay

import (
	"testing"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

func TestPlainInviteIsInsertOnly(t *testing.T) {
	s, base := newTestServer(t)
	code, err := Invite(s.DB(), "x", 600)
	if err != nil {
		t.Fatal(err)
	}
	tok := agent(t, s, "x") // the name joined another way after the invite was minted
	st, body := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
	if st != 409 || body["error"] != "That name is already joined. Ask the owner for a re-key code." {
		t.Fatalf("join = %d %v, want 409 re-key message", st, body)
	}
	var got string
	if err := s.DB().QueryRow("SELECT token_sha256 FROM agents WHERE name='x'").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != p.TokenDigest(tok) {
		t.Fatal("stored token hash changed")
	}
}

func TestRekeyInviteReplacesToken(t *testing.T) {
	s, base := newTestServer(t)
	old := agent(t, s, "x")
	code, joined, err := Rekey(s.DB(), "x", 600)
	if err != nil || !joined {
		t.Fatalf("rekey: %v joined=%v", err, joined)
	}
	st, body := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
	if st != 200 {
		t.Fatalf("join = %d %v", st, body)
	}
	if st, _ := do(t, "GET", base+"/v1/poll", old, "", ""); st != 401 {
		t.Fatalf("old token -> %d, want 401", st)
	}
}
