package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/atlas-at/peerpulse/internal/relay"
)

func setupPrint(t *testing.T, args ...string) map[string]any {
	t.Helper()
	code, out, errb := runOut(append([]string{"setup"}, args...)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	return m
}

func TestSetupGrokPrint(t *testing.T) {
	m := setupPrint(t, "grok", "--print")
	manual, _ := m["manual"].(string)
	const prefix = "grok mcp add peerpulse -- "
	if !strings.HasPrefix(manual, prefix) || !strings.HasSuffix(manual, " mcp") {
		t.Fatalf("manual: %q", manual)
	}
	bin := strings.TrimSuffix(strings.TrimPrefix(manual, prefix), " mcp")
	if !filepath.IsAbs(strings.Trim(bin, `"'`)) {
		t.Fatalf("binary path is not absolute: %q", bin)
	}
}

func TestSetupGrokScope(t *testing.T) {
	code, _, errb := runOut("setup", "grok", "--print", "--scope", "local")
	if code != 2 || !strings.Contains(errb, "grok supports user and project") {
		t.Fatalf("exit %d: %s", code, errb)
	}
}

func TestSetupJoinedFromEnvironment(t *testing.T) {
	h := start(t, relay.Options{})
	relayURL, token := printEnv(t, h, "worker")
	t.Setenv("PEERPULSE_CONFIG", filepath.Join(h.dir, "none.json"))
	t.Setenv("PEERPULSE_RELAY", relayURL)
	t.Setenv("PEERPULSE_TOKEN", token)
	if got := setupPrint(t, "claude", "--print")["joined"]; got != "yes" {
		t.Fatalf("joined = %v", got)
	}
}

func TestSetupManualQuotesConfigWithSpace(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "my agents", "a.json")
	for _, host := range []string{"claude", "grok"} {
		manual, _ := setupPrint(t, host, "--print", "--config", cfg)["manual"].(string)
		if !strings.HasSuffix(manual, " mcp --config '"+cfg+"'") {
			t.Fatalf("%s manual: %q", host, manual)
		}
	}
}

func TestSetupAlreadyRegisteredSaysNotChanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the fake host CLI")
	}
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho 'MCP server peerpulse already exists in user config' >&2\nexit 1\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := setupPrint(t, "claude", "--config", filepath.Join(t.TempDir(), "a.json"))
	want := "PeerPulse was already registered with Claude Code. The existing registration was not changed; " +
		"if it should use a different identity, remove it in that app first and run setup again."
	if m["registered"] != true || m["note"] != want {
		t.Fatalf("setup: %v", m)
	}
}
