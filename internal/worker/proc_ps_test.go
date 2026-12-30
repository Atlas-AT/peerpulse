//go:build !windows && !linux

package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Without lsof KillRun must report an error, not success, but still kill what ps found first.
func TestKillRunWithoutLsofFailsClosed(t *testing.T) {
	l, root := newRun(t)
	var out bytes.Buffer
	p := startEscape(t, l, root, map[string]string{"PP_TEST_CWD": "/"}, &out)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatalf("helper output %q", out.String())
	}
	bin := t.TempDir()
	if err := os.Symlink("/bin/ps", filepath.Join(bin, "ps")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin) // ps but no lsof
	if _, err := KillRun(filepath.Base(l.Root)); err == nil {
		t.Fatal("KillRun reported success without lsof")
	}
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the env-matched escapee was not killed before lsof failed")
		}
	}
}

// M-5: a hung ps or lsof fails the scan after procScanTimeout instead of blocking the run's end.
func TestScanRunHungToolFailsClosed(t *testing.T) {
	defer func(d time.Duration) { procScanTimeout = d }(procScanTimeout)
	procScanTimeout = 300 * time.Millisecond
	for _, hung := range []string{"ps", "lsof"} {
		bin := t.TempDir()
		for _, tool := range []string{"ps", "lsof"} {
			body := "#!/bin/sh\nexec /" + map[string]string{"ps": "bin/ps", "lsof": "usr/sbin/lsof"}[tool] + ` "$@"` + "\n"
			if tool == hung {
				body = "#!/bin/sh\nexec /bin/sleep 60\n"
			}
			if err := os.WriteFile(filepath.Join(bin, tool), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", bin)
		start := time.Now()
		err := scanRun(newRunID(), t.TempDir(), func(int) {})
		if err == nil {
			t.Errorf("%s hung, yet the scan reported success", hung)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s hung the scan for %v", hung, took)
		}
	}
}
