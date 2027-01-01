//go:build unix

package worldgen

import (
	"os"
	"syscall"
)

// A sandboxed generator cannot redirect the host to another file or make it
// wait for a FIFO writer, even if it races a file replacement.
const previewOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func singlePreviewFile(_ *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
