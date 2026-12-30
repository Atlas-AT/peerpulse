//go:build unix

package protocol

import "syscall"

// O_NOFOLLOW refuses a symlink at the final path component; O_NONBLOCK keeps
// a special file swapped in before open from blocking the caller.
const openNoFollow = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
