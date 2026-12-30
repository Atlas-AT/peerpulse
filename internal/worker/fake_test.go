//go:build !windows

package worker

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// fakeAdapter runs a /bin/sh script the test wrote. Watch fails on a line "UNSAFE".
// A line "UNSAFE-LATE" makes Watch fail only at EOF, after the run has ended.
type fakeAdapter struct {
	script    string
	path      string // the binary Detect reports; "" is /bin/sh
	detectErr error
	preRun    func(ctx context.Context) error
	argvCalls atomic.Int32 // Argv is called just before Start
}

func (f *fakeAdapter) Vendor() string { return "claude" }
func (f *fakeAdapter) Detect() (Binary, error) {
	if f.path != "" {
		return Binary{Path: f.path}, f.detectErr
	}
	return Binary{Path: "/bin/sh"}, f.detectErr
}
func (f *fakeAdapter) Probe(context.Context, Binary, Layout, RunOptions, bool) []ProbeResult {
	return nil
}
func (f *fakeAdapter) PreRun(ctx context.Context, _ Binary, _ Layout) error {
	if f.preRun != nil {
		return f.preRun(ctx)
	}
	return nil
}
func (f *fakeAdapter) Argv(b Binary, l Layout, o RunOptions) []string {
	f.argvCalls.Add(1)
	return []string{b.Path, f.script}
}
func (f *fakeAdapter) Env(l Layout, runsRoot string, o RunOptions) ([]string, error) {
	return Env(l, runsRoot, nil), nil
}
func (f *fakeAdapter) Watch(_ Binary, _ RunOptions, stdout io.Reader) error {
	sc := bufio.NewScanner(stdout)
	late := false
	for sc.Scan() {
		switch sc.Text() {
		case "UNSAFE":
			return errors.New("unsafe effective config")
		case "UNSAFE-LATE":
			late = true
		}
	}
	if late {
		return errors.New("unsafe effective config")
	}
	return nil
}

// writeScript writes a /bin/sh script outside the run folder and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "vendor.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
