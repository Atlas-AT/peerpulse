//go:build !windows

package worker

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess is not a real test: the tests re-exec the test binary into it.
func TestHelperProcess(t *testing.T) {
	switch os.Getenv("PP_TEST_HELPER") {
	case "escape":
		// Fork a sleeper into a new session (setsid), out of our process group, then exit.
		// PP_TEST_SLEEPER=/bin/sleep runs a system binary with an empty environment, so only its
		// cwd (PP_TEST_CWD) or the inherited run marker (fd 3, PP_TEST_MARKER=keep) can find it.
		var cmd *exec.Cmd
		if os.Getenv("PP_TEST_SLEEPER") == "/bin/sleep" {
			cmd = exec.Command("/bin/sleep", "60")
			cmd.Env = []string{}
		} else {
			cmd = exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
			cmd.Env = append(os.Environ(), "PP_TEST_HELPER=sleep")
		}
		cmd.Dir = os.Getenv("PP_TEST_CWD")
		if os.Getenv("PP_TEST_MARKER") != "keep" {
			syscall.CloseOnExec(3)
		}
		if os.Getenv("PP_TEST_STDOUT") == "inherit" {
			cmd.Stdout = os.Stdout
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Println(cmd.Process.Pid)
		os.Exit(0)
	case "sleep":
		time.Sleep(2 * time.Minute) // bounded in case cleanup ever fails
		os.Exit(0)
	case "hold":
		f, err := os.Open(os.Getenv("PP_TEST_FILE"))
		if err != nil {
			os.Exit(2)
		}
		defer f.Close()
		fmt.Println("ready")
		time.Sleep(2 * time.Minute)
		os.Exit(0)
	}
}

// newRun makes a run folder under a private HOME's runs root, as the supervisor will.
func newRun(t *testing.T) (Layout, string) {
	t.Setenv("HOME", t.TempDir())
	root, err := RunsRoot()
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 16)
	rand.Read(b)
	l, err := NewLayout(root, hex.EncodeToString(b))
	if err != nil {
		t.Fatal(err)
	}
	return l, root
}

// startEscape starts the escape helper through Proc and returns the escapee's pid.
func startEscape(t *testing.T, l Layout, root string, helperEnv map[string]string, stdout *bytes.Buffer) *Proc {
	id := filepath.Base(l.Root)
	t.Cleanup(func() { KillRun(id) })
	helperEnv["PP_TEST_HELPER"] = "escape"
	p, err := Start([]string{os.Args[0], "-test.run=^TestHelperProcess$"}, Env(l, root, helperEnv), l.Work, nil, stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Stop(0) })
	return p
}

func TestKillRunFindsSetsidEscapee(t *testing.T) {
	cases := []struct {
		name string
		env  func(l Layout) map[string]string
		lock bool // chmod 000 work/a once the escapee sits in work/a/b
	}{
		// Found only by PP_RUN in its environment: cwd outside the run, marker closed.
		{"env", func(Layout) map[string]string { return map[string]string{"PP_TEST_CWD": "/"} }, false},
		// Found only by its cwd deep inside the run folder: no environment, marker closed.
		{"cwd", func(l Layout) map[string]string {
			return map[string]string{"PP_TEST_SLEEPER": "/bin/sleep", "PP_TEST_CWD": filepath.Join(l.Work, "a", "b")}
		}, false},
		// The same, under a folder the vendor made unreadable.
		{"cwd-locked", func(l Layout) map[string]string {
			return map[string]string{"PP_TEST_SLEEPER": "/bin/sleep", "PP_TEST_CWD": filepath.Join(l.Work, "a", "b")}
		}, true},
		// Found only by the inherited marker fd: no environment, cwd outside the run.
		{"marker", func(Layout) map[string]string {
			return map[string]string{"PP_TEST_SLEEPER": "/bin/sleep", "PP_TEST_CWD": "/", "PP_TEST_MARKER": "keep"}
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l, root := newRun(t)
			id := filepath.Base(l.Root)
			if err := os.MkdirAll(filepath.Join(l.Work, "a", "b"), 0o700); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			p := startEscape(t, l, root, c.env(l), &out)
			if err := p.Wait(); err != nil {
				t.Fatalf("helper: %v", err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
			if err != nil {
				t.Fatalf("helper output %q", out.String())
			}
			if c.lock {
				locked := filepath.Join(l.Work, "a")
				if err := os.Chmod(locked, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(locked, 0o700) })
			}
			p.Stop(100 * time.Millisecond)
			if p.Survivors() {
				t.Fatal("the process group survived Stop")
			}
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("the escapee should still be alive outside the group: %v", err)
			}
			n, err := KillRun(id)
			if err != nil || n != 1 {
				t.Fatalf("KillRun = %d, %v; want 1 killed", n, err)
			}
			for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the escapee is still alive after KillRun")
				}
			}
			if n, err := KillRun(id); err != nil || n != 0 {
				t.Fatalf("later scan: KillRun = %d, %v; want 0", n, err)
			}
		})
	}
}

func TestWaitReturnsWhileEscapeeHoldsStdout(t *testing.T) {
	l, root := newRun(t)
	var out bytes.Buffer
	p := startEscape(t, l, root, map[string]string{"PP_TEST_CWD": "/", "PP_TEST_STDOUT": "inherit"}, &out)
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- p.Wait() }()
	select {
	case err := <-done:
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("Wait = %v, want ErrWaitDelay", err)
		}
		t.Logf("Wait returned after %v", time.Since(start).Round(time.Millisecond))
	case <-time.After(waitDelay + 5*time.Second):
		KillRun(filepath.Base(l.Root)) // lets the blocked Wait return
		t.Fatal("Wait hung while an escapee held stdout")
	}
}

func TestKillRunRejectsBadID(t *testing.T) {
	for _, id := range []string{"", "x", strings.Repeat("0A", 16)} {
		if _, err := KillRun(id); err == nil {
			t.Errorf("KillRun accepted id %q", id)
		}
	}
}

func TestStartNeedsRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, env := range [][]string{nil, {"PP_RUN=x"}, {"PP_RUN=" + strings.Repeat("0a", 16)}} { // last: no such run folder
		if p, err := Start([]string{"/bin/sh", "-c", "exit 0"}, env, "/", nil, nil, nil); err == nil {
			p.Wait()
			t.Errorf("Start ran with env %q", env)
		}
	}
}

func TestStopKillsGrandchild(t *testing.T) {
	for _, script := range []string{
		"sleep 300 & echo $!; sleep 300",
		"trap '' TERM; sleep 300 & echo $!; sleep 300", // ignores SIGTERM: needs the SIGKILL after grace
	} {
		t.Run(script, func(t *testing.T) {
			l, _ := newRun(t)
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			p, err := Start([]string{"/bin/sh", "-c", script}, []string{"PATH=/usr/bin:/bin", "PP_RUN=" + filepath.Base(l.Root)}, l.Work, nil, w, io.Discard)
			w.Close()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { KillGroup(p.PGID()) })
			go p.Wait()
			// The grandchild has started once the shell prints its pid.
			if _, err := bufio.NewReader(r).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if !p.Survivors() {
				t.Fatal("no survivors before Stop")
			}
			p.Stop(100 * time.Millisecond)
			for deadline := time.Now().Add(2 * time.Second); p.Survivors(); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the group survived Stop")
				}
			}
		})
	}
}

// The guard is tested as a pure check: a regressed KillGroup(1) would kill(-1, SIGKILL) every process we own.
func TestKillGroupGuard(t *testing.T) {
	for _, pgid := range []int{-5, -1, 0, 1, syscall.Getpgrp()} {
		if safePGID(pgid) {
			t.Errorf("pgid %d is not refused", pgid)
		}
	}
	l, _ := newRun(t)
	p, err := Start([]string{"/bin/sleep", "60"}, []string{"PP_RUN=" + filepath.Base(l.Root)}, l.Work, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { KillGroup(p.PGID()); p.Wait() })
	if !safePGID(p.PGID()) {
		t.Errorf("a child's own group %d is refused", p.PGID())
	}
}

// A file another process of ours holds open, hard-linked into work/, must not get that process killed.
func TestKillRunSparesHardLinkedHolder(t *testing.T) {
	l, _ := newRun(t)
	f := filepath.Join(t.TempDir(), "held")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "PP_TEST_HELPER=hold", "PP_TEST_FILE="+f)
	cmd.Dir = "/"
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-exited })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("holder: %q, %v", line, err)
	}
	if err := os.Link(f, filepath.Join(l.Work, "held")); err != nil {
		t.Fatal(err)
	}
	if n, err := KillRun(filepath.Base(l.Root)); err != nil || n != 0 {
		t.Fatalf("KillRun = %d, %v; want 0 killed", n, err)
	}
	select {
	case <-exited:
		t.Fatal("KillRun killed a process outside the run that holds a hard-linked file")
	case <-time.After(300 * time.Millisecond):
	}
}

// Start refuses a marker that is not a plain file of ours with one link, and never blocks on a FIFO.
func TestStartRefusesBadMarker(t *testing.T) {
	for _, plant := range []string{"fifo", "symlink", "hardlink", "dir"} {
		t.Run(plant, func(t *testing.T) {
			l, _ := newRun(t)
			marker := filepath.Join(l.Root, ".pp-run")
			other := filepath.Join(t.TempDir(), "other")
			os.WriteFile(other, nil, 0o600)
			var err error
			switch plant {
			case "fifo":
				err = syscall.Mkfifo(marker, 0o600)
			case "symlink":
				err = os.Symlink(other, marker)
			case "hardlink":
				err = os.Link(other, marker)
			case "dir":
				err = os.Mkdir(marker, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				p, err := Start([]string{"/bin/sh", "-c", "exit 0"}, []string{"PP_RUN=" + filepath.Base(l.Root)}, l.Work, nil, nil, nil)
				if err == nil {
					p.Wait()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Start accepted the planted marker")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Start blocked on the planted marker")
			}
		})
	}
}

// KillRun on a live Proc kills its leader but leaves the exit status to Wait.
func TestKillRunNeverReapsLiveProc(t *testing.T) {
	l, _ := newRun(t)
	p, err := Start([]string{"/bin/sleep", "60"}, []string{"PP_RUN=" + filepath.Base(l.Root)}, l.Work, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { KillGroup(p.PGID()) })
	if n, err := KillRun(filepath.Base(l.Root)); err != nil || n != 1 {
		t.Fatalf("KillRun = %d, %v; want 1", n, err)
	}
	time.Sleep(200 * time.Millisecond) // give a wrongly started reaper time to win
	var exit *exec.ExitError
	if err := p.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("Wait = %v, want the SIGKILL exit status", err)
	}
}
