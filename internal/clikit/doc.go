// Code synced from orimovo/standards@fd45c74e2aa2 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

// Package clikit is the Go kit of the orimovo CLI standard
// (cli/STANDARD.md in orimovo/standards): terminal detection, the shared
// palette, half-block logos, progress bars, prompts and menus.
//
// Every helper degrades on its own: without a terminal it prints plain
// lines and never asks; with NO_COLOR it drops colour and logos; without
// UTF-8 it falls back to ASCII marks and bars.
//
// Projects that cannot import this module (it lives in an internal repo)
// carry a synced copy made by cli/sync.sh, stamped with the commit it
// came from. Change the kit here, never in a copy.
package clikit
