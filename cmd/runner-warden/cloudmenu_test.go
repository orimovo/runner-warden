package main

import (
	"testing"
	"time"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/cloudlink"
	"github.com/orimovo/runner-warden/internal/configsync"
	"github.com/orimovo/runner-warden/internal/daemon"
)

func labels(items []clikit.Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Label
	}
	return out
}

func sameLabels(t *testing.T, got []clikit.Item, want ...string) {
	t.Helper()
	l := labels(got)
	if len(l) != len(want) {
		t.Fatalf("got %q, want %q", l, want)
	}
	for i := range want {
		if l[i] != want[i] {
			t.Fatalf("got %q, want %q", l, want)
		}
	}
}

func TestSyncChoices(t *testing.T) {
	sameLabels(t, syncChoices(configsync.Status{}))
	linked := configsync.Status{Repo: "orimovo/infra", Path: "home-ci/config.toml", Ref: "main"}
	sameLabels(t, syncChoices(linked), "Sync now")
	linked.Rejected, linked.Result = "9ec3db4aa", configsync.ResultRejected
	sameLabels(t, syncChoices(linked), "Sync now", retryLabel)
}

func TestCloudChoices(t *testing.T) {
	sameLabels(t, cloudChoices(cloudlink.Info{}), "Link")
	sameLabels(t, cloudChoices(cloudlink.Info{Linked: true, Connected: true}), "Keep it", "Link again", "Unlink")
	sameLabels(t, cloudChoices(cloudlink.Info{Linked: true, Revoked: "removed"}), "Link again", "Unlink")
}

func TestDoctorCloud(t *testing.T) {
	cases := []struct {
		in    cloudlink.Info
		lv    level
		fixes bool
	}{
		{cloudlink.Info{}, lvInfo, false},
		{cloudlink.Info{Linked: true, WorkspaceName: "orimovo", HostName: "home-ci", Connected: true, LastReport: time.Now()}, lvOK, false},
		{cloudlink.Info{Linked: true, WorkspaceName: "orimovo", LastError: "dial tcp: timeout"}, lvWarn, true},
		{cloudlink.Info{Linked: true, WorkspaceName: "orimovo", Revoked: "removed"}, lvFail, true},
	}
	for _, c := range cases {
		in := c.in
		d := &doc{exe: "runner-warden", rep: &daemon.StatusReport{CloudLink: &in}}
		d.cloud()
		if len(d.findings) != 1 {
			t.Fatalf("%+v: findings %+v", c.in, d.findings)
		}
		f := d.findings[0]
		if f.Section != "Cloud" || f.Level != c.lv || (f.Fix != nil && f.Fix.argv != nil) != c.fixes {
			t.Errorf("%+v: got %+v", c.in, f)
		}
	}
}
