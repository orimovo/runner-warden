//go:build !windows

package config

import (
	"io/fs"
	"syscall"
)

// fileUID is the owning user of a file; -1 when it cannot be told.
func fileUID(fi fs.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid)
	}
	return -1
}
