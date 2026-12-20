package hostsetup

import (
	"context"
	"errors"
	"testing"
)

func TestWSLDistro(t *testing.T) {
	for exec, want := range map[string]string{
		"wsl -d Ubuntu -u root --":             "Ubuntu",
		"wsl --distribution Debian -u root --": "Debian",
		"wsl -u root --":                       "",
		"sudo -n":                              "",
		"":                                     "",
	} {
		if got := WSLDistro(exec); got != want {
			t.Errorf("%q: %q, want %q", exec, got, want)
		}
	}
}

func TestAutoFix(t *testing.T) {
	ran := 0
	fix := func(context.Context) error { ran++; return nil }
	fixed, err := AutoFix(context.Background(), []Check{{Name: "ok", OK: true}, {Name: "docker", Fix: fix}})
	if err != nil || len(fixed) != 1 || fixed[0] != "docker" || ran != 1 {
		t.Fatalf("%v %v %d", fixed, err, ran)
	}
	if _, err := AutoFix(context.Background(), []Check{{Name: "systemd", Detail: "turn it on"}, {Name: "docker", Fix: fix}}); err == nil || ran != 1 {
		t.Fatal("a check with no fix stops and says what to do")
	}
	if _, err := AutoFix(context.Background(), []Check{{Name: "docker", Fix: func(context.Context) error { return errors.New("apt") }}}); err == nil {
		t.Fatal("a failed fix is an error")
	}
}
