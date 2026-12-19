//go:build unix

package autocache

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var rustupLocks sync.Map // rustupDir -> *sync.Mutex

// LockRustup serialises installs and pruning in one RUSTUP_HOME: a mutex for
// this process and a flock for other processes (a remote host's agent runs
// per call). The caller releases it.
func LockRustup(rustupDir string) (func(), error) {
	m, _ := rustupLocks.LoadOrStore(rustupDir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	f, err := os.OpenFile(filepath.Join(rustupDir, LockFile), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a lock file in the scope dir
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil { //nolint:gosec // fd fits an int
		_ = f.Close()
		mu.Unlock()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // fd fits an int
		_ = f.Close()
		mu.Unlock()
	}, nil
}
