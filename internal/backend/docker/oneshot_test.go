package docker

import (
	"context"
	"strings"
	"testing"

	"github.com/orimovo/runner-warden/internal/toolchain"
)

func TestRunOnceMountsOnlyTheDirAndRunsArgv(t *testing.T) {
	api := &fakeAPI{}
	b := testBackend(t, api)
	code, err := b.RunOnce(context.Background(), toolchain.OneShot{
		Image: "img:1", UID: 1234, Dir: "/c/scope",
		Env: map[string]string{"RUSTUP_HOME": "/c/scope/rustup"},
		Cmd: []string{"rustup", "toolchain", "install", "1.91.1"}, MemBytes: 1 << 30,
	})
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
	c, hc := api.created[0], api.hostCfgs[0]
	if c.Image != "img:1" || c.User != "1234:1234" || len(c.Entrypoint) != 1 || c.Entrypoint[0] != "rustup" || len(c.Cmd) != 3 {
		t.Fatalf("%+v", c)
	}
	if len(hc.Binds) != 1 || hc.Binds[0] != "/c/scope:/c/scope" || hc.Memory != 1<<30 {
		t.Fatalf("%+v", hc)
	}
	found := false
	for _, e := range c.Env {
		found = found || strings.HasPrefix(e, "RUSTUP_HOME=")
	}
	if !found || len(api.removed) != 1 {
		t.Fatal("env set and container removed")
	}
}
