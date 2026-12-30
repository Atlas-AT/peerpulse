//go:build !windows

package worker

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCollectFIFONeverBlocks(t *testing.T) {
	l := newWork(t)
	if err := syscall.Mkfifo(filepath.Join(l.Work, "f.txt"), 0o600); err != nil {
		t.Skip("no fifo")
	}
	done := make(chan struct{})
	go func() { defer close(done); wantOutputs(t, l, []string{"f.txt"}, 100) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Collect blocked on a FIFO")
	}
}
