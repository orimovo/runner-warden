package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

// restartWaitMax bounds the wait for a service's operations before a
// restart; the service has its own, shorter limit.
const restartWaitMax = 31 * time.Minute

// waitBeforeRestart asks instance inst's service to let operations such as
// a cleanup finish before it is restarted, and to take no new ones. A
// service that is not running, or too old to know the call, is restarted
// straight away.
func waitBeforeRestart(ctx context.Context, inst, reason string, out io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, restartWaitMax)
	defer cancel()
	r, err := hookapi.NewClient(config.SocketPath(inst)).Quiesce(ctx, hookapi.QuiesceRequest{Reason: reason})
	if err != nil || len(r.Operations) == 0 {
		return
	}
	if r.TimedOut {
		fmt.Fprintf(out, "  %s still running; restarting runner-warden@%s anyway\n", strings.Join(r.Operations, ", "), inst)
		return
	}
	fmt.Fprintf(out, "  waited for %s to finish before restarting runner-warden@%s\n", strings.Join(r.Operations, ", "), inst)
}
