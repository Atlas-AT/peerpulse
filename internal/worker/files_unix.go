//go:build !windows

package worker

import (
	"os"
	"syscall"
)

// O_NONBLOCK so a FIFO swapped in after the Lstat cannot hang the open. os.Root adds O_NOFOLLOW itself
// and follows links that stay inside the root, so os.SameFile after the open is what catches a swap.
const (
	openFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW
	dirFlags  = syscall.O_NONBLOCK | syscall.O_NOFOLLOW | syscall.O_DIRECTORY
)

func singleLink(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Getuid())
}
