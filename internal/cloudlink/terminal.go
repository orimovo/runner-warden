package cloudlink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

type commandFactory func(context.Context, string, ...string) *exec.Cmd

func (a *Agent) terminalEnabled(actions string) bool {
	return runtime.GOOS == "linux" && a.Terminal && actions == config.CloudAll
}

type terminalOutput struct {
	Text      string `json:"text"`
	ExitCode  int    `json:"exit_code"`
	Truncated bool   `json:"truncated"`
}

const terminalLimit = 32 << 10
const terminalReady = "rw-terminal-ready\n"

// Keep draining the pipe after the limit so a verbose process cannot block.
type terminalBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

func (b *terminalBuffer) Write(p []byte) (int, error) {
	n := min(len(p), terminalLimit+len(terminalReady)-b.buf.Len())
	b.buf.Write(p[:n])
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func (a *Agent) runTerminal(parent context.Context, command string) (any, error) {
	// The manager enforces its own deadline even if the agent disconnects.
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	start := a.terminalCommand
	if start == nil {
		start = exec.CommandContext
	}
	cmd := start(ctx, "/usr/bin/systemd-run", "--quiet", "--wait", "--collect", "--pipe",
		"--no-ask-password", "--service-type=exec", "--description=Runner Warden diagnostic",
		"-p", "DynamicUser=yes", "-p", "NoNewPrivileges=yes", "-p", "CapabilityBoundingSet=",
		"-p", "ProtectSystem=strict", "-p", "ProtectHome=yes", "-p", "PrivateTmp=yes",
		"-p", "PrivateDevices=yes", "-p", "ProtectProc=invisible", "-p", "PrivateIPC=yes",
		"-p", "PrivateNetwork=yes", "-p", "SystemCallFilter=~@network-io @mount @privileged @aio",
		"-p", "SystemCallErrorNumber=EPERM",
		"-p", "SystemCallArchitectures=native", "-p", "RestrictNamespaces=yes",
		"-p", "ProtectKernelTunables=yes", "-p", "ProtectControlGroups=yes",
		"-p", "ProtectKernelModules=yes", "-p", "ProtectKernelLogs=yes",
		"-p", "InaccessiblePaths=-/etc/runner-warden -/var/lib/runner-warden -/run/runner-warden",
		"-p", "MemoryMax=128M", "-p", "MemorySwapMax=0", "-p", "TasksMax=32",
		"-p", "CPUQuota=50%", "-p", "LimitFSIZE=8388608", "-p", "LimitCORE=0",
		"-p", "RuntimeMaxSec=30s", "-p", "TimeoutStopSec=1s", "-p", "KillMode=control-group",
		"--", "/bin/sh", "-s")
	// No host credentials or user input in argv, environment or unit metadata.
	// A fixed prefix distinguishes launcher errors from a shell exiting nonzero.
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	guard := fmt.Sprintf("uid=$(/usr/bin/id -u) && [ \"$uid\" -gt 0 ] && [ \"$uid\" -ne %d ] || exit 1\nprintf '%s'\n", os.Geteuid(), terminalReady)
	cmd.Stdin = strings.NewReader(guard + command + "\n")
	var capture terminalBuffer
	cmd.Stdout, cmd.Stderr = &capture, &capture
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	raw, ready := strings.CutPrefix(capture.buf.String(), terminalReady)
	if !ready || cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
		return nil, errors.New("isolated terminal unavailable or interrupted")
	}
	out := terminalOutput{Text: strings.ToValidUTF8(raw, "?"), ExitCode: cmd.ProcessState.ExitCode(), Truncated: capture.truncated}
	if err != nil {
		return out, fmt.Errorf("terminal exited with status %d", out.ExitCode)
	}
	return out, nil
}
