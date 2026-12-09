package configsync

import (
	"io/fs"
	"syscall"
)

// fileGID is a file's group; -1 when it cannot be told.
func fileGID(fi fs.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return -1
}
