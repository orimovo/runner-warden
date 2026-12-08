// Code synced from orimovo/standards@e45ccd948393 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

//go:build unix

package clikit

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func notifyResize(c chan os.Signal) { signal.Notify(c, syscall.SIGWINCH) }

// waitInput reports whether fd has input within d.
func waitInput(fd int, d time.Duration) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}} //nolint:gosec // a terminal's fd fits
	n, err := unix.Poll(fds, int(d/time.Millisecond))
	if errors.Is(err, unix.EINTR) {
		return false, nil
	}
	return n > 0, err
}
