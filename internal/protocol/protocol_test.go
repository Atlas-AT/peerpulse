package protocol

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEncodeMatchesPythonCanonicalForm(t *testing.T) {
	// Golden values produced by PeerPulse 0.3 (json.dumps, sort_keys, ensure_ascii).
	cases := []struct {
		in   any
		want string
	}{
		{map[string]any{"b": 1, "a": []any{"x", true, nil}, "é": "z"}, `{"a":["x",true,null],"b":1,"\u00e9":"z"}`},
		{"q\"\\\n\t\r\b\f\x01\x7f é ☃ 😀 </script>&", `"q\"\\\n\t\r\b\f\u0001\u007f \u00e9 \u2603 \ud83d\ude00 </script>&"`},
		{map[string]any{"size": 10, "path": "a/b.txt"}, `{"path":"a/b.txt","size":10}`},
	}
	for _, c := range cases {
		if got := string(Encode(c.in)); got != c.want {
			t.Errorf("Encode = %s, want %s", got, c.want)
		}
	}
}

func TestParseJSONIsStrict(t *testing.T) {
	for _, bad := range []string{`{"a":1,"a":2}`, `{"a":NaN}`, `{} {}`, "\xff", `[1,]`, ``} {
		if _, err := ParseJSON([]byte(bad)); err == nil {
			t.Errorf("ParseJSON(%q) accepted", bad)
		}
	}
	v, err := ParseJSON([]byte(` {"a":[1,{"b":null}]} `))
	if err != nil || string(Encode(v)) != `{"a":[1,{"b":null}]}` {
		t.Errorf("round trip: %v %s", err, Encode(v))
	}
}

func TestNamesAndLists(t *testing.T) {
	for _, bad := range []any{"", "/abs", "a//b", "../x", "a/./b", `a\b`, "c:x", "x/.TaskParcel-Receipt.JSON", 7, "a\nb"} {
		if _, err := RelativeName(bad); err == nil {
			t.Errorf("RelativeName(%v) accepted", bad)
		}
	}
	if _, err := FileList([]any{"a.txt", "A.TXT"}, 8, true); err == nil {
		t.Error("case-duplicate paths accepted")
	}
	if _, err := FileList([]any{"a", "a/b"}, 8, true); err == nil {
		t.Error("file that is also a parent accepted")
	}
	if _, err := PeerValue("Alice"); err == nil {
		t.Error("uppercase peer accepted")
	}
	if _, err := PeerValue("alice\n"); err == nil {
		t.Error("peer with trailing newline accepted")
	}
}

func TestCheckFiles(t *testing.T) {
	good := NewFile("a.txt", []byte("hello\n")).Wire()
	parse := func(m map[string]any) any { v, _ := ParseJSON(Encode([]any{m})); return v }
	if files, err := CheckFiles(parse(good)); err != nil || string(files[0].Data) != "hello\n" {
		t.Fatalf("good file refused: %v", err)
	}
	for name, change := range map[string]func(map[string]any){
		"size":   func(m map[string]any) { m["size"] = 5 },
		"digest": func(m map[string]any) { m["sha256"] = "00" },
		"base64": func(m map[string]any) { m["data"] = "aGVsbG8K\n" },
		"extra":  func(m map[string]any) { m["mode"] = "x" },
	} {
		m := NewFile("a.txt", []byte("hello\n")).Wire()
		change(m)
		if _, err := CheckFiles(parse(m)); err == nil {
			t.Errorf("bad %s accepted", name)
		}
	}
}

func TestReceiptDetectsChanges(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello\n"), 0o600)
	receipt, err := ReceiptData("demo", root, []string{"hello.txt"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := ParseJSON(Encode(receipt))
	if n, err := VerifyData(parsed, "demo", root, []string{"hello.txt"}); err != nil || n != 1 {
		t.Fatalf("unchanged file refused: %v", err)
	}
	if _, err := VerifyData(parsed, "other", root, nil); err == nil {
		t.Error("wrong task ID accepted")
	}
	if _, err := VerifyData(parsed, "demo", root, []string{"missing.txt"}); err == nil {
		t.Error("missing required file accepted")
	}
	os.WriteFile(filepath.Join(root, "hello.txt"), []byte("Hello\n"), 0o600)
	if _, err := VerifyData(parsed, "demo", root, nil); err == nil {
		t.Error("modified file accepted")
	}
	os.Remove(filepath.Join(root, "hello.txt"))
	os.Symlink("/etc/hostname", filepath.Join(root, "hello.txt"))
	if _, err := VerifyData(parsed, "demo", root, nil); err == nil {
		t.Error("symlink accepted")
	}
}

func TestCheckURL(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:8787", "https://relay.your-tailnet.ts.net", "https://relay.example/"} {
		if _, err := CheckURL(ok); err != nil {
			t.Errorf("CheckURL(%s): %v", ok, err)
		}
	}
	for _, bad := range []string{"http://example.com", "https://u:p@x.example", "https://x.example/path", "https://x.example?q=1", "ftp://x", "http://127.0.0.1:0"} {
		if _, err := CheckURL(bad); err == nil {
			t.Errorf("CheckURL(%s) accepted", bad)
		}
	}
}

func TestRefusedComponents(t *testing.T) {
	for path, ok := range map[string]bool{
		".git/config": false, "a/.GIT/config": false, ".Claude/settings.json": false, ".mcp.json": false,
		"x/.peerpulse/in/a": false, ".codex/x": false, ".agents/x": false,
		"git/config": true, "docs/.github/x.yml": true, "claude.md": true,
	} {
		if _, err := RelativeName(path); (err == nil) != ok {
			t.Errorf("RelativeName(%q) err = %v, want ok=%v", path, err, ok)
		}
	}
}

func TestReservedPreviousReceipt(t *testing.T) {
	for path, want := range map[string]bool{
		"previous-receipt.json": true, "Previous-Receipt.JSON": true, "a/previous-receipt.json": false,
		"previous-receipt.json/x": true, "PREVIOUS-RECEIPT.json/a/b": true,
	} {
		if got := Reserved(path); got != want {
			t.Errorf("Reserved(%q) = %v, want %v", path, got, want)
		}
	}
	if _, err := RelativeName("previous-receipt.json"); err != nil {
		t.Errorf("RelativeName must accept previous-receipt.json: %v", err)
	}
}

func TestContractVersion(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{"task_id": "t1", "scope": "s", "allowed": []any{"a"}, "not_allowed": []any{"b"}, "expected_files": []any{}}
	}
	if _, err := ValidateTask(base()); err != nil {
		t.Fatalf("absent: %v", err)
	}
	m := base()
	m["contract_version"] = json.Number("1")
	if _, err := ValidateTask(m); err != nil {
		t.Fatalf("1: %v", err)
	}
	for _, bad := range []any{json.Number("2"), "1", json.Number("1.0"), nil, true} {
		m := base()
		m["contract_version"] = bad
		if _, err := ValidateTask(m); err == nil || err.Error() != "Only contract_version 1 is supported." {
			t.Errorf("contract_version %#v: %v", bad, err)
		}
	}
	m = base()
	m["contract_versions"] = json.Number("1")
	if _, err := ValidateTask(m); err == nil {
		t.Error("unknown key accepted")
	}
}
