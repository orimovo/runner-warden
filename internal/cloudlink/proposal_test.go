package cloudlink

import (
	"context"
	"testing"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/configsync"
	gh "github.com/orimovo/runner-warden/internal/github"
)

func TestSignedConfigProposal(t *testing.T) {
	const args = `{"source":"org/repo/config.toml@main","commit":"abc","changes":{"lanes":"4"}}`
	const url = "https://github.com/org/repo/pull/7"
	fc, _, _ := setupWith(t, config.CloudSafe, &fakeHost{plan: plan}, nil, func(a *Agent) {
		a.Propose = func(ctx context.Context, p configsync.Proposal) (gh.PR, error) {
			if _, ok := ctx.Deadline(); !ok || p.Commit != "abc" || p.Source != "org/repo/config.toml@main" || p.Changes["lanes"] != "4" {
				t.Error("missing deadline or incorrect proposal")
			}
			return gh.PR{Number: 7, URL: url}, nil
		}
	})
	fc.send(Command{ID: "draft", Action: ActConfigPropose, Args: args})
	res := fc.result(t)
	out, ok := res.Output.(map[string]any)
	if !res.OK || !ok || len(out) != 2 || out["url"] != url || out["number"] != float64(7) {
		t.Fatalf("unexpected result: %+v", res)
	}
	fc.send(Command{ID: "bad", Action: ActConfigPropose, Args: args[:len(args)-1] + `,"target":"other"}`})
	if !fc.result(t).Refused {
		t.Fatal("unexpected field accepted")
	}
	ro, _, _ := setupWith(t, config.CloudReadOnly, &fakeHost{plan: plan}, nil, func(a *Agent) {
		a.Propose = func(context.Context, configsync.Proposal) (gh.PR, error) {
			t.Error("read-only proposal dispatched")
			return gh.PR{}, nil
		}
	})
	ro.send(Command{ID: "read-only", Action: ActConfigPropose, Args: args})
	if !ro.result(t).Refused {
		t.Fatal("read-only proposal accepted")
	}
}
