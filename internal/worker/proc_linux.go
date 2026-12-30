package worker

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var subreaper struct {
	once sync.Once
	err  error
}

// setSubreaper makes us the parent of orphaned descendants, so double-fork escapees stay ours.
func setSubreaper() error {
	subreaper.once.Do(func() {
		const prSetChildSubreaper = 36
		if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); e != 0 {
			subreaper.err = e
		}
	})
	return subreaper.err
}

// reapGroup reaps the group's orphans that were reparented to us; only safe once the leader is reaped.
func reapGroup(pgid int) {
	for {
		if pid, err := syscall.Wait4(-pgid, nil, syscall.WNOHANG, nil); err != nil || pid <= 0 {
			return
		}
	}
}

// reap collects a killed process if it is our (adopted) child; ECHILD otherwise.
func reap(pid int) { go syscall.Wait4(pid, nil, 0, nil) }

// scanRun calls kill for each of our processes, other than us, that belongs to run id: PP_RUN=id in
// the environment, or, when root (the resolved run folder, "" if gone) is set, a cwd or open fd
// (the inherited marker included) anywhere inside it.
func scanRun(id, root string, kill func(pid int)) error {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	want := []byte("PP_RUN=" + id)
	inRun := func(link string) bool {
		p, err := os.Readlink(link)
		return err == nil && root != "" && (p == root || strings.HasPrefix(p, root+"/"))
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := "/proc/" + e.Name()
		fi, err := os.Stat(dir)
		if err != nil || fi.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			continue
		}
		if b, err := os.ReadFile(dir + "/environ"); err == nil && hasEntry(b, want) || inRun(dir+"/cwd") {
			kill(pid)
			continue
		}
		fds, _ := os.ReadDir(dir + "/fd") // gone, or not readable
		for _, fd := range fds {
			if inRun(dir + "/fd/" + fd.Name()) {
				kill(pid)
				break
			}
		}
	}
	return nil
}

func hasEntry(environ, want []byte) bool {
	for kv := range bytes.SplitSeq(environ, []byte{0}) {
		if bytes.Equal(kv, want) {
			return true
		}
	}
	return false
}
