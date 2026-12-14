package linux

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func fakeProc(t *testing.T, root string, pid, uid, adj int, comm, exe string) {
	t.Helper()
	dir := filepath.Join(root, "proc", strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"status":        "Name:\t" + comm + "\nUid:\t" + strconv.Itoa(uid) + "\t0\t0\t0\n",
		"comm":          comm + "\n",
		"oom_score_adj": strconv.Itoa(adj) + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
}

func TestSessionSweep(t *testing.T) {
	root := t.TempDir()
	fakeProc(t, root, 10, 1000, 0, "tmux: server", "/usr/bin/tmux")
	fakeProc(t, root, 11, 1000, 0, "1.2.3", "/opt/agent/versions/1.2.3 (deleted)")
	fakeProc(t, root, 12, 1000, -600, "compiler", "/usr/bin/compiler") // inherited
	fakeProc(t, root, 13, 1000, 200, "dbus-daemon", "/usr/bin/dbus-daemon")
	fakeProc(t, root, 14, 1000, -900, "other", "/usr/bin/other") // set by someone else
	fakeProc(t, root, 15, 1001, -600, "compiler", "/usr/bin/compiler")

	g := SessionGuard{
		Host: Host{Root: root}, Log: slog.New(slog.DiscardHandler),
		Users: []SessionUser{{UID: 1000, Score: -600, Protect: []string{"tmux: server", "/opt/agent/versions/*"}}},
	}
	if err := g.Sweep(); err != nil {
		t.Fatal(err)
	}
	for pid, want := range map[int]string{10: "-600", 11: "-600", 12: "0", 13: "200", 14: "-900", 15: "-600"} {
		b, err := os.ReadFile(filepath.Join(root, "proc", strconv.Itoa(pid), "oom_score_adj")) //nolint:gosec // test fixture path
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(b)); got != want {
			t.Errorf("pid %d score = %s, want %s", pid, got, want)
		}
	}
}

func TestSessionApplyAndLift(t *testing.T) {
	var calls []string
	g := SessionGuard{
		Host: Host{Run: func(_ context.Context, name string, args ...string) error {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil
		}},
		Users:  []SessionUser{{UID: 1000, MemoryMax: 1024}, {UID: 1001, SwapMax: 2048}},
		Marker: filepath.Join(t.TempDir(), "session-slices"),
	}
	if err := g.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	g.Users = g.Users[1:] // first user removed from the config
	if err := g.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := g.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl set-property --runtime user-1000.slice MemoryMax=1024 MemorySwapMax=infinity",
		"systemctl set-property --runtime user-1001.slice MemoryMax=infinity MemorySwapMax=2048",
		"systemctl set-property --runtime user-1000.slice MemoryMax=infinity MemorySwapMax=infinity",
		"systemctl set-property --runtime user-1001.slice MemoryMax=infinity MemorySwapMax=2048",
		"systemctl set-property --runtime user-1001.slice MemoryMax=infinity MemorySwapMax=2048",
	}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}
