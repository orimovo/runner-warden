package core

import (
	"context"
	"fmt"
)

type cmdLogKey struct{}

// WithCmdLog returns a context whose cleanup steps report each command they
// run (`docker image rm …`, `rm -rf …`, `tart delete …`) to f, so a person
// watching can follow along. f must be safe to call from any goroutine.
func WithCmdLog(ctx context.Context, f func(line string)) context.Context {
	return context.WithValue(ctx, cmdLogKey{}, f)
}

// CmdLog reports one line to the context's command log, if it has one.
func CmdLog(ctx context.Context, format string, a ...any) {
	if f, ok := ctx.Value(cmdLogKey{}).(func(string)); ok && f != nil {
		f(fmt.Sprintf(format, a...))
	}
}

// SizeText writes bytes the way the command log does: GB, or MB when small.
func SizeText(b int64) string {
	switch {
	case b < 0:
		return "?"
	case b >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(b)/1e9)
	default:
		return fmt.Sprintf("%d MB", b/1e6)
	}
}
