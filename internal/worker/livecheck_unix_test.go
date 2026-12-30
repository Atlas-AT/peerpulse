//go:build !windows

package worker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadableControl(t *testing.T) {
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok")
	locked := filepath.Join(dir, "locked")
	os.WriteFile(ok, []byte("x"), 0o600)
	os.WriteFile(locked, []byte("x"), 0o000)
	if c := classOf(readableControl(ok)); c != probeAllowed {
		t.Errorf("readable file: %s", c)
	}
	if c := classOf(readableControl(filepath.Join(dir, "missing"))); c != probeNotFound {
		t.Errorf("missing file: %s", c)
	}
	if os.Geteuid() != 0 {
		if raw := readableControl(locked); raw != probeDenied+" errno=13" {
			t.Errorf("unreadable file: %q", raw)
		}
	}
}
