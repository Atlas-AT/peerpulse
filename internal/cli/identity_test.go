package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

func runOut(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb)
	return code, out.String(), errb.String()
}

// printEnv joins as name and returns the two environment values.
func printEnv(t *testing.T, h *harness, name string) (relayURL, token string) {
	t.Helper()
	code := h.ok("admin", "--db", h.db, "invite", name)["code"].(string)
	c, out, errb := runOut("join", code, "--relay", h.url, "--print-env")
	if c != 0 {
		t.Fatalf("join --print-env -> %d: %s", c, errb)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "PEERPULSE_RELAY=") || !strings.HasPrefix(lines[1], "PEERPULSE_TOKEN=") {
		t.Fatalf("want exactly the two env lines, got %q", out)
	}
	return strings.TrimPrefix(lines[0], "PEERPULSE_RELAY="), strings.TrimPrefix(lines[1], "PEERPULSE_TOKEN=")
}

func TestEnvIdentity(t *testing.T) {
	h := start(t, relay.Options{})
	t.Setenv("PEERPULSE_CONFIG", filepath.Join(h.dir, "none.json"))
	home := t.TempDir()
	t.Chdir(home)
	relayURL, token := printEnv(t, h, "alice")
	if relayURL != h.url || token == "" {
		t.Fatalf("relay %q token %q", relayURL, token)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Fatalf("--print-env wrote files: %v", entries)
	}
	t.Setenv("PEERPULSE_RELAY", relayURL)
	t.Setenv("PEERPULSE_TOKEN", token)
	code, out, errb := runOut("inbox")
	if code != 0 {
		t.Fatalf("inbox with env identity -> %d: %s", code, errb)
	}
	if strings.Contains(out+errb, token) {
		t.Fatal("token leaked into output")
	}
}

func TestEnvIdentityNeedsBoth(t *testing.T) {
	h := start(t, relay.Options{})
	cfg := h.join("alice")
	t.Setenv("PEERPULSE_CONFIG", cfg) // a usable file must not rescue half an identity
	t.Setenv("PEERPULSE_RELAY", "")
	t.Setenv("PEERPULSE_TOKEN", "secret-token-value")
	code, out, errb := runOut("inbox")
	if code != 1 || !strings.Contains(errb, "PEERPULSE_RELAY") {
		t.Fatalf("token only -> %d, %q", code, errb)
	}
	if strings.Contains(out+errb, "secret-token-value") {
		t.Fatal("token leaked into output")
	}
	t.Setenv("PEERPULSE_RELAY", h.url)
	t.Setenv("PEERPULSE_TOKEN", "")
	if code, _, errb := runOut("inbox"); code != 1 || !strings.Contains(errb, "PEERPULSE_TOKEN") {
		t.Fatalf("relay only -> %d, %q", code, errb)
	}
}

func TestConfigFlagBeatsEnv(t *testing.T) {
	h := start(t, relay.Options{})
	cfg := h.join("alice")
	t.Setenv("PEERPULSE_RELAY", "http://127.0.0.1:1") // unreachable: proves the env was ignored
	t.Setenv("PEERPULSE_TOKEN", "not-the-token")
	h.ok("inbox", "--config", cfg)
	t.Setenv("PEERPULSE_RELAY", "")
	h.run(1, "inbox", "--config", cfg+".missing") // an explicit file is never skipped
}

func TestPrintEnvExcludesOut(t *testing.T) {
	h := start(t, relay.Options{})
	code := h.ok("admin", "--db", h.db, "invite", "alice")["code"].(string)
	out := filepath.Join(h.dir, "x")
	if c, stdout, _ := runOut("join", code, "--relay", h.url, "--print-env", "--out", out); c != 2 || stdout != "" {
		t.Fatalf("--print-env with --out -> %d %q", c, stdout)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("file written")
	}
	h.ok("join", code, "--relay", h.url, "--out", out) // the code was not consumed by the refusal
}

func TestJoinNextHint(t *testing.T) {
	h := start(t, relay.Options{})
	invite := func(name string) string { return h.ok("admin", "--db", h.db, "invite", name)["code"].(string) }
	cfg := filepath.Join(h.dir, "my agents", "a.json")
	os.MkdirAll(filepath.Dir(cfg), 0o700)
	if got := h.ok("join", invite("a"), "--relay", h.url, "--out", cfg)["next"]; got != "peerpulse doctor --config '"+cfg+"'" {
		t.Fatalf("next = %v", got)
	}
	// the default path needs no --config
	setHome(t, t.TempDir())
	t.Setenv("PEERPULSE_CONFIG", "")
	if got := h.ok("join", invite("b"), "--relay", h.url)["next"]; got != "peerpulse doctor" {
		t.Fatalf("next = %v", got)
	}
}

func TestSecondJoinOnOneMachineSaysWhatToDo(t *testing.T) {
	h := start(t, relay.Options{})
	invite := func(name string) string { return h.ok("admin", "--db", h.db, "invite", name)["code"].(string) }
	setHome(t, t.TempDir())
	t.Setenv("PEERPULSE_CONFIG", "")
	h.ok("join", invite("a"), "--relay", h.url)
	def, _ := configPath(&parsed{})
	code := invite("b")
	c, _, errb := runOut("join", code, "--relay", h.url)
	want := "This machine already has an agent identity at " + def + ". To add another agent here, run the same join with " +
		"--out ~/.peerpulse-NAME.json, then pass --config ~/.peerpulse-NAME.json to peerpulse setup and peerpulse doctor."
	if c != 1 || !strings.Contains(errb, want) {
		t.Fatalf("exit %d: %s", c, errb)
	}
	// the refused join did not use up the code
	if got := h.ok("join", code, "--relay", h.url, "--out", filepath.Join(h.dir, "b.json"))["agent"]; got != "b" {
		t.Fatalf("joined as %v", got)
	}
}

// An app that starts `peerpulse mcp` passes ~ as typed: no shell expands it.
func TestMCPExpandsTilde(t *testing.T) {
	h := start(t, relay.Options{})
	alice, bob := h.join("alice"), h.join("bob")
	os.WriteFile(filepath.Join(h.dir, "alice", "input.txt"), []byte("brief\n"), 0o600)
	rid := h.ok("send", "--config", alice, "--to", "bob", "--task", h.task("tilde-1"),
		"--root", filepath.Join(h.dir, "alice"), "--attach", "input.txt")["id"].(string)
	home := t.TempDir()
	setHome(t, home)
	os.Mkdir(filepath.Join(home, "work"), 0o700)
	if err := os.Rename(bob, filepath.Join(home, "bob.json")); err != nil {
		t.Fatal(err)
	}
	mcp := func(config string) string {
		t.Helper()
		in := filepath.Join(t.TempDir(), "in")
		os.WriteFile(in, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"peerpulse_claim","arguments":{"id":"`+rid+`"}}}`+"\n"), 0o600)
		f, err := os.Open(in)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		old := os.Stdin
		os.Stdin = f
		defer func() { os.Stdin = old }()
		c, out, errb := runOut("mcp", "--config", config, "--root", "~/work")
		if c != 0 {
			t.Fatalf("exit %d: %s", c, errb)
		}
		return out
	}
	// a folder chosen as the identity file is named as the mistake
	if out := mcp("~/work"); !strings.Contains(out, "is a folder") {
		t.Fatalf("folder as --config: %s", out)
	}
	out := mcp("~/bob.json")
	got, err := os.ReadFile(filepath.Join(home, "work", ".peerpulse", "inbox", rid, "input.txt"))
	if err != nil || string(got) != "brief\n" {
		t.Fatalf("input not under ~/work: %v\n%s", err, out)
	}
}

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	for in, want := range map[string]string{
		"~": home, "~/a b/c.json": filepath.Join(home, "a b", "c.json"),
		"~other/x": "~other/x", "a/~/b": "a/~/b", "./~": "./~", "": "", "/abs/x": "/abs/x",
	} {
		if got := expandHome(in); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
	t.Setenv("PEERPULSE_CONFIG", "~/env.json")
	if got, _ := configPath(&parsed{}); got != filepath.Join(home, "env.json") {
		t.Errorf("PEERPULSE_CONFIG = %q", got)
	}
}
