package linux

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type fakeAccounts struct {
	exists     bool
	groups     string
	sudo       string
	keys       string
	ran        []string
	keysWrites int
}

func (f *fakeAccounts) run(_ context.Context, stdin, name string, args ...string) (string, error) {
	f.ran = append(f.ran, name)
	switch name {
	case "getent":
		if !f.exists {
			return "", errors.New("exit status 2")
		}
		return "worker:x:1002:1002::/home/worker:/bin/bash\n", nil
	case "useradd":
		f.exists = true
	case "id":
		return f.groups, nil
	case "sudo":
		return f.sudo, nil
	case "runuser":
		if strings.HasPrefix(args[len(args)-1], "cat ") {
			return f.keys, nil
		}
		f.keys = stdin
		f.keysWrites++
	}
	return "", nil
}

func TestEnsureRestrictedCreatesAndInstallsKeys(t *testing.T) {
	f := &fakeAccounts{groups: "worker\n", sudo: "User worker is not allowed to run sudo on host.\n", keys: "ssh-ed25519 MANUAL\n"}
	a := Accounts{Run: f.run}
	for range 2 {
		if err := a.EnsureRestricted(context.Background(), "worker", []string{"ssh-ed25519 NEW"}); err != nil {
			t.Fatal(err)
		}
	}
	want := "ssh-ed25519 MANUAL\n" + keysBegin + "\nssh-ed25519 NEW\n" + keysEnd + "\n"
	if f.keys != want || f.keysWrites != 1 {
		t.Fatalf("keys = %q after %d writes, want %q after 1", f.keys, f.keysWrites, want)
	}
}

func TestEnsureRestrictedRefusesPrivilege(t *testing.T) {
	for name, f := range map[string]*fakeAccounts{
		"group":      {exists: true, groups: "worker docker\n"},
		"extraGroup": {exists: true, groups: "worker control\n"},
		"sudoRule":   {exists: true, groups: "worker\n", sudo: "User worker may run the following commands\n"},
	} {
		err := Accounts{Run: f.run}.EnsureRestricted(context.Background(), "worker", []string{"ssh-ed25519 NEW"}, "control")
		if err == nil || f.keysWrites != 0 {
			t.Errorf("%s: err = %v, key writes = %d; want refusal and none", name, err, f.keysWrites)
		}
	}
}
