//go:build windows

package worker

import "os"

const (
	openFlags = 0
	dirFlags  = 0
)

// shortcut: Windows has no nlink in os.FileInfo; hard links are not detected there.
func singleLink(os.FileInfo) bool { return true }

// Workers are not supported on Windows: no worker file is ever accepted there.
func ownedByMe(os.FileInfo) bool { return false }
