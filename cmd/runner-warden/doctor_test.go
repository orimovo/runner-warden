package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/orimovo/runner-warden/internal/clikit"
	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/core"
)

func TestParseProps(t *testing.T) {
	m := parseProps("LoadState=loaded\nActiveState=failed\nResult=exit-code\nExecMainStatus=1\nActiveEnterTimestamp=Tue 2026-12-09 18:02:11 UTC\n")
	if m["ActiveState"] != "failed" || m["ExecMainStatus"] != "1" || m["ActiveEnterTimestamp"] != "Tue 2026-12-09 18:02:11 UTC" {
		t.Fatalf("%v", m)
	}
}

func TestJudgeMemoryBudget(t *testing.T) {
	const gib = 1 << 30
	for _, c := range []struct {
		budget, total int64
		want          level
	}{
		{9 * gib, 11 * gib, lvOK},
		{11 * gib, 11*gib + gib/2, lvWarn},
		{14 * gib, 11 * gib, lvFail},
	} {
		if l, d := judgeMemoryBudget(c.budget, c.total); l != c.want {
			t.Errorf("%d of %d: %v (%s)", c.budget, c.total, l, d)
		}
	}
}

func TestJudgeScopes(t *testing.T) {
	if l, _ := judgeScopes([]string{"repo", "admin:org", "workflow"}, []string{"repo", "admin:org"}, []string{"workflow"}); l != lvOK {
		t.Fatal("all there")
	}
	if l, d := judgeScopes([]string{"repo"}, []string{"repo", "admin:org"}, nil); l != lvFail || !strings.Contains(d, "admin:org") {
		t.Fatalf("missing admin:org: %v %s", l, d)
	}
	if l, _ := judgeScopes([]string{"repo"}, []string{"repo"}, []string{"workflow"}); l != lvWarn {
		t.Fatal("workflow is only a warning")
	}
	if l, _ := judgeScopes([]string{"unknown"}, []string{"repo"}, nil); l != lvOK {
		t.Fatal("fine-grained tokens list no scopes")
	}
}

func TestParseLinuxProbeAndJudge(t *testing.T) {
	p := parseLinuxProbe("rw:runner-warden v0.20.0 (abc, 2026-12-09)\nmem:12240000000\ndisk:5368709120 107374182400\ndocker:28.5.2\n")
	if p.Version != "v0.20.0" || !p.DockerUp || p.DiskFree != 5<<30 || p.Mem != 12240000000 {
		t.Fatalf("%+v", p)
	}
	h := config.LinuxHost{Name: "ovh-ci-1", MemoryBudget: 9 << 30}
	fs := judgeLinuxHost(h, "Linux ovh", "v0.21.0", p, []string{"rw", "cleanup"})
	var warns []string
	for _, f := range fs {
		if f.Level == lvWarn {
			warns = append(warns, f.Detail)
		}
	}
	if len(warns) != 2 || !strings.Contains(warns[0], "v0.20.0") || !strings.Contains(warns[1], "free") {
		t.Fatalf("version and disk warnings: %q", warns)
	}
	down := parseLinuxProbe("rw:missing\nmem:\ndisk:\ndocker:down\n")
	if down.Version != "" || down.DockerUp {
		t.Fatalf("%+v", down)
	}
	if fs := judgeLinuxHost(h, "x", "v1", down, nil); fs[1].Level != lvFail {
		t.Fatal("Docker down is a failure")
	}
}

func TestJudgeMacDisk(t *testing.T) {
	const gib = 1 << 30
	fs := judgeMacDisk(core.HostDisk{Host: "kyle-mac", GuestFree: 4 * gib, MinGuestFree: 10 * gib, HostFree: 50 * gib, MinHostFree: 20 * gib, ToolCache: 11 * gib, ToolCacheMax: 10 * gib},
		[]string{"rw", "mac", "cleanup", "kyle-mac"})
	if fs[0].Level != lvFail || fs[0].Fix == nil || fs[0].Fix.Command != "runner-warden mac cleanup kyle-mac" {
		t.Fatalf("%+v", fs[0])
	}
	if fs[1].Level != lvWarn {
		t.Fatal("tool cache over budget")
	}
	ok := judgeMacDisk(core.HostDisk{Host: "m", GuestFree: 30 * gib, HostFree: 60 * gib, MinGuestFree: 10 * gib, MinHostFree: 20 * gib, ToolCache: -1}, []string{"rw"})
	if len(ok) != 1 || ok[0].Level != lvOK {
		t.Fatalf("%+v", ok)
	}
}

func TestGHCRRepos(t *testing.T) {
	cfg := &config.Config{Linux: config.Linux{Image: "ghcr.io/orimovo/runner:2.330@sha256:abc", Base: "ubuntu:24.04"},
		Costs: []config.Cost{{Image: "ghcr.io/orimovo/runner:other"}, {Image: "ghcr.io/orimovo/xcode-runner"}}}
	got := ghcrRepos(cfg)
	if strings.Join(got, ",") != "orimovo/runner,orimovo/xcode-runner" {
		t.Fatal(got)
	}
}

func TestReportFixesAreDistinctWorstFirst(t *testing.T) {
	restart := &doctorFix{Command: "sudo systemctl restart x", argv: []string{"systemctl"}}
	rep := &doctorReport{Findings: []finding{
		{Level: lvWarn, Fix: &doctorFix{Command: "runner-warden update", argv: []string{"u"}}},
		{Level: lvFail, Fix: restart},
		{Level: lvFail, Fix: restart},
		{Level: lvFail, Fix: &doctorFix{Command: "edit it yourself"}}, // advice only
		{Level: lvOK, Fix: &doctorFix{Command: "never", argv: []string{"n"}}},
	}}
	fx := rep.fixes()
	if len(fx) != 2 || fx[0] != restart || fx[1].Command != "runner-warden update" {
		t.Fatalf("%+v", fx)
	}
}

func TestRenderDoctorPlain(t *testing.T) {
	old := ui
	defer func() { ui = old }()
	var out bytes.Buffer
	ui = clikit.Profile{Out: &out, Width: 80}
	rep := &doctorReport{User: "kyle", Findings: []finding{
		{Section: "Service", Name: "Service", Level: lvFail, Detail: "runner-warden@home-ci is not running (failed)",
			Fix: &doctorFix{Command: "sudo systemctl restart runner-warden@home-ci", argv: []string{"x"}}, More: []string{"last log lines:", "boom"}},
		{Section: "Access", Name: "Control group", Level: lvOK, Detail: "kyle is in runner-warden"},
	}, NeedRoot: []string{"the config"}}
	renderDoctor(&out, rep)
	s := out.String()
	for _, want := range []string{"  Service\n", "  x Service  runner-warden@home-ci is not running", "      fix: sudo systemctl restart", "      boom",
		"  + Control group  kyle is in runner-warden", "Skipped as kyle: the config", "1 problem.", "runner-warden doctor --fix"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "\x1b") {
		t.Error("no colour codes in plain output")
	}
	b, _ := json.Marshal(rep.Findings[0])
	if !strings.Contains(string(b), `"level":"fail"`) || strings.Contains(string(b), "argv") {
		t.Fatalf("json: %s", b)
	}
}
