// Code synced from orimovo/standards@fd45c74e2aa2 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

//go:build !unix

package clikit

import (
	"os"
	"time"
)

// Windows sends no resize signal; the next key redraws at the new size.
func notifyResize(chan os.Signal) {}

func waitInput(int, time.Duration) (bool, error) { return true, nil }
