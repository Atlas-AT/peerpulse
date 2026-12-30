//go:build !windows

package worker

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// markerName is a file in the run folder that every process of the run inherits open as fd 3, so
// KillRun can find escapees that dropped PP_RUN. It sits outside work/ and tmp/, the vendor's folders.
const markerName = ".pp-run"

// waitDelay bounds how long Wait waits for stdout/stderr after the leader exits, so an escapee
// holding the pipes cannot hang it; Wait then returns exec.ErrWaitDelay.
const waitDelay = 3 * time.Second

// live holds the leader pids of Procs whose Wait has not returned, so KillRun never reaps one
// (that would steal its exit status from Wait). Start registers under the same lock it starts with.
var live = struct {
	sync.Mutex
	pids map[int]bool
}{pids: map[int]bool{}}

// Proc is a vendor CLI running as the leader of its own process group.
type Proc struct {
	cmd    *exec.Cmd
	waited chan struct{}
}

// Start runs argv (no shell) with exactly env, in dir, as a new process group. env must carry the
// PP_RUN of an existing run folder under RunsRoot; the child inherits that run's marker as fd 3.
func Start(argv, env []string, dir string, stdin io.Reader, stdout, stderr io.Writer) (*Proc, error) {
	if len(argv) == 0 {
		return nil, errors.New("no command")
	}
	id := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PP_RUN="); ok {
			id = v // the last one wins, as in os/exec
		}
	}
	if !runIDPattern.MatchString(id) {
		return nil, errors.New("env has no valid PP_RUN")
	}
	runs, err := RunsRoot()
	if err != nil {
		return nil, err
	}
	// O_NONBLOCK: a planted FIFO must not block us; checkMarker then refuses it.
	path, flags := filepath.Join(runs, id, markerName), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK
	marker, err := os.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		marker, err = os.OpenFile(path, flags, 0) // made by an earlier Start of this run
	}
	if err != nil {
		return nil, err
	}
	defer marker.Close()
	if err := checkMarker(marker.Stat()); err != nil {
		return nil, err
	}
	if err := setSubreaper(); err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append([]string{}, env...) // never nil: nil would inherit our whole environment
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, stdin, stdout, stderr
	cmd.ExtraFiles = []*os.File{marker}
	cmd.WaitDelay = waitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	live.Lock()
	defer live.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	live.pids[cmd.Process.Pid] = true
	return &Proc{cmd: cmd, waited: make(chan struct{})}, nil
}

// checkMarker accepts only a regular file of ours with a single link: a hard link would let
// another file's holders pass for the run's processes.
func checkMarker(fi fs.FileInfo, err error) error {
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Getuid()) || st.Nlink != 1 {
		return errors.New("the run marker is not a plain file of ours")
	}
	return nil
}

// PGID is the process group id, which is also the leader's pid.
func (p *Proc) PGID() int { return p.cmd.Process.Pid }

// Wait waits for the leader to exit. Call it once. It returns exec.ErrWaitDelay if a descendant
// still held stdout or stderr waitDelay after the leader exited.
func (p *Proc) Wait() error {
	defer close(p.waited)
	err := p.cmd.Wait()
	live.Lock()
	delete(live.pids, p.PGID())
	live.Unlock()
	return err
}

// Stop sends SIGTERM to the group, then SIGKILL if anything is left after grace.
func (p *Proc) Stop(grace time.Duration) {
	syscall.Kill(-p.PGID(), syscall.SIGTERM)
	for deadline := time.Now().Add(grace); p.Survivors() && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if p.Survivors() {
		KillGroup(p.PGID())
	}
}

// Survivors reports whether any process (zombies included) is left in the group.
// The leader stays a zombie until Wait returns.
func (p *Proc) Survivors() bool {
	select {
	case <-p.waited:
		reapGroup(p.PGID())
	default:
	}
	return syscall.Kill(-p.PGID(), 0) == nil
}

// KillGroup sends SIGKILL to a process group, for recovery. It refuses pgids that would reach
// our own group, init or every process we own.
func KillGroup(pgid int) {
	if safePGID(pgid) {
		syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

func safePGID(pgid int) bool { return pgid > 1 && pgid != syscall.Getpgrp() }

// KillRun kills every process of ours that belongs to run runID: PP_RUN=runID in its environment,
// its cwd inside the run folder, or the run's inherited marker open. This catches setsid and
// double-fork escapees that left the group. It repeats until none are left (at most 10 s), and
// kills what each scan step finds before the next step runs, so a later scan error still returns
// after the earlier matches were killed.
// Contract: call it after the run's Procs' Wait has returned, and before Layout.Remove (once the
// folder is gone, only the environment is checked). A live Proc's leader is killed but never reaped.
// Not found: a process that clears its environment, closes the marker and leaves the run folder.
func KillRun(runID string) (killed int, err error) {
	root, err := runRoot(runID)
	if err != nil {
		return 0, err
	}
	seen := map[int]bool{}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		found := 0
		err := scanRun(runID, root, func(pid int) {
			found++
			if syscall.Kill(pid, syscall.SIGKILL) == nil && !seen[pid] {
				seen[pid] = true
				live.Lock()
				if !live.pids[pid] {
					reap(pid)
				}
				live.Unlock()
			}
		})
		if err != nil || found == 0 {
			return len(seen), err
		}
		if time.Now().After(deadline) {
			return len(seen), fmt.Errorf("%d processes of run %s survived SIGKILL", found, runID)
		}
	}
}

// runRoot resolves run runID's folder ("" if gone): ps, lsof and /proc report real paths.
func runRoot(runID string) (string, error) {
	if !runIDPattern.MatchString(runID) {
		return "", errors.New("invalid run id")
	}
	runs, err := RunsRoot()
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(filepath.Join(runs, runID))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return root, err
}

// KillRunGroup is KillRun for recovery, given the pgid recorded before a crash. After a restart or
// a reboot that pgid may belong to an unrelated group, so the group is signalled only if KillRun's
// detectors match one of its members to the run (a pgid is not reused while any member lives).
// It then waits, at most 10 s, until the group is gone, and runs KillRun for everything else.
func KillRunGroup(runID string, pgid int) error {
	root, err := runRoot(runID)
	if err != nil {
		return err
	}
	ours := false
	if safePGID(pgid) {
		err := scanRun(runID, root, func(pid int) {
			if g, err := syscall.Getpgid(pid); err == nil && g == pgid {
				ours = true
			}
		})
		if err != nil {
			return err
		}
	}
	if ours {
		KillGroup(pgid)
		for deadline := time.Now().Add(10 * time.Second); syscall.Kill(-pgid, 0) == nil; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				return fmt.Errorf("process group %d of run %s survived SIGKILL", pgid, runID)
			}
		}
	}
	_, err = KillRun(runID)
	return err
}
