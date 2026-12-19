//go:build !unix

package autocache

import "sync"

var rustupLocks sync.Map // rustupDir -> *sync.Mutex

// LockRustup is the in-process lock only: no flock here.
func LockRustup(rustupDir string) (func(), error) {
	m, _ := rustupLocks.LoadOrStore(rustupDir, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock, nil
}
