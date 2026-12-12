//go:build linux

package cloudlink

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/config"
)

func TestTerminalPermissionAndArguments(t *testing.T) {
	capability := config.CloudAll
	a := New("t", "test", &fakeHost{}, func() string { return capability }, nil)
	a.terminalCommand = func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("refused command reached the launcher")
		return nil
	}
	check := func(input string) {
		t.Helper()
		_, err := a.run(t.Context(), Command{Action: ActTerminal, Args: input}, nil)
		if !errors.Is(err, errRefused) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unexpected refusal: %v", err)
		}
	}
	const valid = `{"command":"echo secret"}`
	now := time.Now().Unix()
	c := Command{ID: "default-off", HostID: "host", IssuedAt: now, ExpiresAt: now + 60, Action: ActTerminal, Args: valid}
	c.Sign("key")
	if res := a.handle(t.Context(), "key", "host", c, nil); !res.Refused || strings.Contains(res.Error, "secret") {
		t.Fatal("signed command should be refused without host opt-in")
	}
	check(valid)
	a.Terminal = true
	for _, capability = range []string{config.CloudSafe, config.CloudReadOnly, "", "invalid"} {
		check(valid)
	}
	capability = config.CloudAll
	for _, input := range []string{"", "{}", `{"command":" "}`, `{"command":"x\u0000"}`, `{"command":1}`, valid + "{}", `{"command":"x","secret":true}`, `{"command":"` + strings.Repeat("é", 1025) + `"}`} {
		check(input)
	}
}

func TestTerminalSignedResult(t *testing.T) {
	fc, _, _ := setupWith(t, config.CloudAll, &fakeHost{plan: plan}, nil, func(a *Agent) {
		a.Terminal = true
		a.terminalCommand = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if name != "/usr/bin/systemd-run" || strings.Contains(strings.Join(args, " "), "secret") {
				t.Errorf("unexpected launcher or exposed command")
			}
			for _, want := range []string{"--pipe", "--wait", "DynamicUser=yes", "NoNewPrivileges=yes", "PrivateNetwork=yes", "ProtectHome=yes", "ProtectSystem=strict", "PrivateTmp=yes", "PrivateDevices=yes", "ProtectProc=invisible", "RuntimeMaxSec=30s", "MemoryMax=128M", "TasksMax=32", "/bin/sh", "-s"} {
				if !slices.Contains(args, want) {
					t.Errorf("missing %s", want)
				}
			}
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) > 30*time.Second {
				t.Error("missing terminal deadline")
			}
			// Inspect stdin without interpreting it.
			return exec.CommandContext(ctx, "/bin/sh", "-c", `grep -qx 'echo secret' || exit 1
printf 'rw-terminal-ready\nstdout\n'
printf 'stderr\n' >&2
exit 7`)
		}
	})
	fc.send(Command{ID: "report-terminal", Action: ActReport})
	if !fc.result(t).OK {
		t.Fatal("report failed")
	}
	fc.send(Command{ID: "terminal-7", Action: ActTerminal, Args: `{"command":"echo secret"}`})
	res := fc.result(t)
	out, ok := res.Output.(map[string]any)
	if res.CommandID != "terminal-7" || res.OK || res.Refused || !ok || out["exit_code"] != float64(7) || out["text"] != "stdout\nstderr\n" || out["truncated"] != false || strings.Contains(res.Error, "secret") {
		t.Fatalf("unexpected terminal result: %+v", res)
	}
	select {
	case rep := <-fc.reports:
		if !rep.Terminal {
			t.Error("missing terminal permission")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing report")
	}
}

func TestTerminalLimitsAndFailure(t *testing.T) {
	a := New("t", "test", &fakeHost{}, func() string { return config.CloudAll }, nil)
	a.Terminal = true
	script := `printf 'rw-terminal-ready\n'; head -c 65536 /dev/zero`
	a.terminalCommand = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/bin/sh", "-c", script)
	}
	args, _ := json.Marshal(map[string]string{"command": strings.Repeat("é", 1024)})
	v, err := a.run(t.Context(), Command{Action: ActTerminal, Args: string(args)}, nil)
	out, ok := v.(terminalOutput)
	if err != nil || !ok || len(out.Text) != terminalLimit || !out.Truncated || out.ExitCode != 0 {
		t.Fatalf("unexpected terminal output length %d or error %v", len(out.Text), err)
	}
	script = "echo unavailable >&2; exit 1"
	if v, err := a.runTerminal(t.Context(), "secret"); v != nil || err == nil {
		t.Error("launcher failure treated as a shell result")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.runTerminal(ctx, "secret"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation: %v", err)
	}
}
