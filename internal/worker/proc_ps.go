//go:build !windows && !linux

package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// procScanTimeout bounds each ps and lsof call: both list our processes in well under a second,
// so 30 s only trips on a hang, which then fails KillRun closed. Variable for tests.
var procScanTimeout = 30 * time.Second

func setSubreaper() error { return nil }

// Orphans go to launchd, which reaps them.
func reapGroup(int) {}
func reap(int)      {}

// scanRun calls kill for each of our processes, other than us, that belongs to run id, in three
// steps, each killing before the next runs:
//  1. ps -E appends the environment after the command: PP_RUN=id as an exact whitespace-bounded
//     token. macOS hides the environment of its own platform binaries (/bin/sh, /bin/sleep).
//  2. lsof cwd entries of our uid inside root (the resolved run folder, "" if gone). Only cwds:
//     lsof matches open files by inode, so a hard link the vendor makes in work/ would otherwise
//     point at unrelated processes, and a cwd scan does not have to read the (chmod-able) tree.
//  3. lsof holders of the run's marker, which every process of the run inherits as fd 3.
//
// Only pids that the same ps pass shows with our uid are ever passed to kill.
func scanRun(id, root string, kill func(pid int)) error {
	ctx, cancel := context.WithTimeout(context.Background(), procScanTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-E", "-ww", "-o", "pid=", "-o", "uid=", "-o", "command=").Output()
	if err != nil {
		return err
	}
	want, uid := "PP_RUN="+id, strconv.Itoa(os.Getuid())
	ours := map[int]bool{} // never signal another uid's process
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != uid {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		ours[pid] = true
		for _, tok := range f[2:] {
			if tok == want {
				kill(pid)
				delete(ours, pid) // killed once per scan
				break
			}
		}
	}
	if root == "" {
		return nil
	}
	out2, err := lsof("-a", "-u", uid, "-d", "cwd", "-Fpn")
	if err != nil {
		return err
	}
	pid := 0
	for line := range strings.Lines(out2) {
		line = strings.TrimSuffix(line, "\n")
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n") && ours[pid]:
			if p := line[1:]; p == root || strings.HasPrefix(p, root+"/") {
				kill(pid)
				delete(ours, pid)
			}
		}
	}
	marker := filepath.Join(root, markerName)
	fi, err := os.Lstat(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // no Start yet
	}
	if err := checkMarker(fi, err); err != nil {
		return err
	}
	out3, err := lsof("-t", "--", marker)
	if err != nil {
		return err
	}
	for _, s := range strings.Fields(out3) {
		if pid, err := strconv.Atoi(s); err == nil && ours[pid] {
			kill(pid)
			delete(ours, pid)
		}
	}
	return nil
}

// lsof runs lsof. It exits 1 when it lists nothing; a real failure also writes to stderr. A missing
// lsof is an error: KillRun must not report success without its scans.
func lsof(args ...string) (string, error) {
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), procScanTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "lsof", args...)
	cmd.Stderr, cmd.WaitDelay = &stderr, time.Second
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && stderr.Len() == 0) {
		return "", fmt.Errorf("lsof: %v: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return string(out), nil
}
