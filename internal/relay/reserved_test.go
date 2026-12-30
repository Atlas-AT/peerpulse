package relay

import "testing"

const emptyFile = `{"path":"previous-receipt.json","size":0,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","data":""}`

func TestReservedNameRefusedAtReply(t *testing.T) {
	_, base, rid, bob := claimedTask(t)
	want := "previous-receipt.json is reserved for pipelines."
	// reply carrying the reserved name
	if code, v := do(t, "POST", base+"/v1/tasks/"+rid+"/reply", bob, "", `{"note":"x","files":[`+emptyFile+`]}`); code != 400 || v["error"] != want {
		t.Fatalf("reply -> %d %v", code, v)
	}
}

func TestReservedNameRefusedAtSend(t *testing.T) {
	s, base := newTestServer(t)
	tok := map[string]string{}
	for _, name := range []string{"alice", "bob"} {
		code, err := Invite(s.DB(), name, 600)
		if err != nil {
			t.Fatal(err)
		}
		_, v := do(t, "POST", base+"/v1/join", "", "", `{"code":"`+code+`"}`)
		tok[name], _ = v["token"].(string)
	}
	want := "previous-receipt.json is reserved for pipelines."
	task := `{"task_id":"t1","scope":"s","allowed":["a"],"not_allowed":["b"],"expected_files":["previous-receipt.json"]}`
	if code, v := do(t, "POST", base+"/v1/tasks", tok["alice"], "", `{"to":"bob","files":[],"task":`+task+`}`); code != 400 || v["error"] != want {
		t.Fatalf("expected_files -> %d %v", code, v)
	}
	task = `{"task_id":"t1","scope":"s","allowed":["a"],"not_allowed":["b"],"expected_files":[]}`
	if code, v := do(t, "POST", base+"/v1/tasks", tok["alice"], "", `{"to":"bob","files":[`+emptyFile+`],"task":`+task+`}`); code != 400 || v["error"] != want {
		t.Fatalf("attached -> %d %v", code, v)
	}
}
