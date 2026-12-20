package daemon

import (
	"io/fs"
	"path/filepath"
	"syscall"
)

// allocated is the disk space the files below dir take up: their allocated
// blocks, so a sparse VM disk counts what it holds, not its nominal size.
// A missing dir is 0.
func allocated(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			n += st.Blocks * 512
		} else {
			n += info.Size()
		}
		return nil
	})
	return n
}
