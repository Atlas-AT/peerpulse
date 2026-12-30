//go:build !windows

package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// swapAt runs fn the first time the hook sees rel, then checks Collect fails with ErrOutputs without blocking.
func swapAt(t *testing.T, hook *func(string), l Layout, rel string, expected []string, max int64, fn func(full string)) {
	t.Helper()
	fired := false
	*hook = func(r string) {
		if r == rel && !fired {
			fired = true
			fn(filepath.Join(l.Work, filepath.FromSlash(r)))
		}
	}
	t.Cleanup(func() { *hook = nil })
	done := make(chan struct{})
	go func() { defer close(done); wantOutputs(t, l, expected, max) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Collect blocked")
	}
	if !fired {
		t.Fatal("hook never fired")
	}
}

func TestSwapFileForFIFO(t *testing.T) {
	l := newWork(t)
	put(t, l, "f.txt", "f")
	swapAt(t, &afterLstat, l, "f.txt", []string{"f.txt"}, 10, func(full string) {
		os.Remove(full)
		if err := syscall.Mkfifo(full, 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSwapFileForOtherFile(t *testing.T) {
	l := newWork(t)
	put(t, l, "f.txt", "f")
	swapAt(t, &afterLstat, l, "f.txt", []string{"f.txt"}, 10, func(full string) {
		// create first, then rename over, so the new file cannot reuse the old inode
		os.WriteFile(full+".new", []byte("other"), 0o600)
		os.Rename(full+".new", full)
	})
}

func TestSwapFileForHardLink(t *testing.T) {
	l := newWork(t)
	put(t, l, "f.txt", "f")
	out := filepath.Join(t.TempDir(), "l")
	// same inode, link count rises after the Lstat
	swapAt(t, &afterLstat, l, "f.txt", []string{"f.txt"}, 10, func(full string) {
		if err := os.Link(full, out); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSwapDirForFIFO(t *testing.T) {
	l := newWork(t)
	put(t, l, "a/c.txt", "c")
	swapAt(t, &afterLstat, l, "a", []string{"a/c.txt"}, 10, func(full string) {
		os.RemoveAll(full)
		if err := syscall.Mkfifo(full, 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSwapDirForSymlink(t *testing.T) {
	l := newWork(t)
	put(t, l, "a/c.txt", "c")
	// the link target lives in the skipped .peerpulse folder and holds the same expected name
	put(t, l, ".peerpulse/other/c.txt", "c")
	swapAt(t, &afterLstat, l, "a", []string{"a/c.txt"}, 10, func(full string) {
		os.RemoveAll(full)
		if err := os.Symlink(filepath.Join(".peerpulse", "other"), full); err != nil {
			t.Skip("no symlinks")
		}
	})
}

func TestFileGrowsAfterOpenIsNotReadPastLimit(t *testing.T) {
	l := newWork(t)
	put(t, l, "f.txt", "f")
	fired := false
	afterFstat = func(rel string) {
		fired = true
		os.Truncate(filepath.Join(l.Work, rel), 256<<20) // sparse
	}
	t.Cleanup(func() { afterFstat = nil })
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	wantOutputs(t, l, []string{"f.txt"}, 10)
	runtime.ReadMemStats(&m1)
	if !fired {
		t.Fatal("hook never fired")
	}
	if got := m1.TotalAlloc - m0.TotalAlloc; got > 32<<20 {
		t.Fatalf("allocated %d bytes reading a grown file", got)
	}
}

func TestSwapWorkForLink(t *testing.T) {
	l := newWork(t)
	put(t, l, "KEY", "k")
	target := t.TempDir()
	os.WriteFile(filepath.Join(target, "KEY"), []byte("secret"), 0o600)
	swapAt(t, &afterLstat, l, ".", []string{"KEY"}, 10, func(string) {
		os.Rename(l.Work, l.Work+".old")
		if err := os.Symlink(target, l.Work); err != nil {
			t.Skip("no symlinks")
		}
	})
}

func TestSwapWorkForFIFO(t *testing.T) {
	l := newWork(t)
	put(t, l, "KEY", "k")
	swapAt(t, &afterLstat, l, ".", []string{"KEY"}, 10, func(string) {
		os.Rename(l.Work, l.Work+".old")
		if err := syscall.Mkfifo(l.Work, 0o600); err != nil {
			t.Error(err)
		}
	})
}
