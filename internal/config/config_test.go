package config

import (
	"github.com/orimovo/runner-warden/internal/core"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const sample = `
prefix = "my-ci"

[limits]
memory_budget = "22GiB"

[linux]
enabled = true

[[cache]]
name = "pub"
host_path = "/opt/ci-cache/flutter-pub"
env = "PUB_CACHE"

[[cost]]
match = "acme/app/*/maestro*"
mem = "15GiB"

[[target]]
org = "acme"

[[target]]
repo = "me/tool"
`

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(write(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	if c.Instance != "my-ci" || c.StateDir != "/var/lib/runner-warden/my-ci" {
		t.Fatalf("instance defaults: %+v", c)
	}
	if c.Limits.DefaultJobMem == 0 || c.Hang.Idle == 0 || c.Limits.CPUOvercommit != 1 {
		t.Fatal("limits/hang defaults missing")
	}
	if c.Caches[0].Mode != "shared" || c.Caches[0].ContainerPath != c.Caches[0].HostPath || c.Caches[0].UID != 1001 {
		t.Fatalf("cache defaults: %+v", c.Caches[0])
	}
	if !c.Targets[0].Core().IsOrg() || c.Targets[1].Core().Repo != "tool" {
		t.Fatal("target conversion")
	}
	if c.CloudActions() != CloudSafe {
		t.Fatalf("cloud.actions default = %q", c.CloudActions())
	}
	if c.Cloud.Terminal {
		t.Fatal("cloud.terminal must be off unless set")
	}
	if c.CloudJobLogs() {
		t.Fatal("cloud.job_logs must be off unless set")
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]string{
		"no prefix":           `[limits]` + "\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n",
		"no budget":           `prefix="my-ci"` + "\n[linux]\nenabled=true\n",
		"windows no licence":  `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[windows]\nenabled=true\n",
		"bad target":          `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[target]]\norg=\"a\"\nrepo=\"a/b\"\n",
		"bad cost":            `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[cost]]\nmatch=\"a/b\"\nmem=\"1GiB\"\n",
		"root bind":           `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\nallowed_binds=[\"/\"]\n",
		"relative bind":       `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\nallowed_binds=[\"data\"]\n",
		"bad persistent glob": `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\npersistent_names=[\"dev-[\"]\n",
		"empty persistent":    `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\npersistent_names=[\"\"]\n",
		"bad volume keep":     `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[volume_gc]\nkeep=[\"dev-[\"]\n",
		"empty volume keep":   `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[volume_gc]\nkeep=[\"\"]\n",
		"negative volume age": `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[volume_gc]\nmin_age=\"-1h\"\n",
		"unknown key":         `prefix="my-ci"` + "\nbogus=1\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n",
		"overcommit too high": `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\ncpu_overcommit=5\n[linux]\nenabled=true\n",
		"overcommit below 1":  `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\ncpu_overcommit=0.5\n[linux]\nenabled=true\n",
		"bad cloud actions":   `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[cloud]\nactions=\"everything\"\n",
	}
	for name, s := range cases {
		if _, err := Load(write(t, s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestSaveRoundTrip(t *testing.T) {
	c, err := Load(write(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "out.toml")
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Limits.MemoryBudget != c.Limits.MemoryBudget || len(c2.Targets) != 2 {
		t.Fatal("round trip mismatch")
	}
}

const hostsOnly = `prefix="my-ci"
[limits]
memory_budget="1GiB"
[windows]
enabled=true
[[windows.host]]
name="pc"
address="pc.tail:2200"
targets=["*"]
[[target]]
org="acme"
os=["windows"]
`

func TestWindowsHostsOnly(t *testing.T) {
	c, err := Load(write(t, hostsOnly))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Windows.Members()
	if len(m) != 1 || !m[0].IsRemote() || m[0].Remote != "pc.tail:2200" {
		t.Fatalf("%+v", m)
	}
	if (WindowsHost{Address: "10.0.0.5"}).SSHAddr() != "10.0.0.5:22" {
		t.Fatal("default port")
	}
}

func TestWindowsHostCPULimit(t *testing.T) {
	for v, ok := range map[string]bool{"0": true, "1": true, "64": true, "65": false, "-1": false} {
		s := strings.Replace(hostsOnly, "address=", "cpus="+v+"\naddress=", 1)
		c, err := Load(write(t, s))
		if (err == nil) != ok {
			t.Errorf("cpus %s: err = %v", v, err)
		}
		if ok && err == nil && strconv.Itoa(c.Windows.Members()[0].CPUs) != v {
			t.Errorf("cpus %s: member has %d", v, c.Windows.Members()[0].CPUs)
		}
	}
}

func TestWindowsHostRejects(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[windows]\nenabled=true\n"
	for name, s := range map[string]string{
		"no address":   "[[windows.host]]\nname=\"pc\"\ntargets=[\"*\"]\n",
		"no targets":   "[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\n",
		"bad logon":    "[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\ntask_logon=\"Batch\"\n",
		"user in addr": "[[windows.host]]\nname=\"pc\"\naddress=\"me@pc\"\ntargets=[\"*\"]\n",
		"dup name":     "[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n[[windows.host]]\nname=\"pc\"\naddress=\"pc2\"\ntargets=[\"*\"]\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestLinuxHosts(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n"
	c, err := Load(write(t, base+"[[linux.host]]\nname=\"pc-wsl\"\naddress=\"pc.tail\"\nexec=\"wsl -u root --\"\ntargets=[\"o\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	h := c.Linux.Hosts[0]
	if h.SSHAddr() != "pc.tail:22" || h.SSHUser != "root" || h.MaxConcurrent != 0 || h.MemoryBudget != 0 || h.Binary != "/usr/local/bin/runner-warden" {
		t.Fatalf("defaults %+v", h)
	}
	if c.Linux.SSHKeyFile != c.Windows.SSHKeyFile || !h.Serves(core.Target{Owner: "o", Repo: "r"}) || h.Serves(core.Target{Owner: "x"}) {
		t.Fatalf("key %s / serves", c.Linux.SSHKeyFile)
	}
	c, err = Load(write(t, base+"[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nmemory_budget=\"28GiB\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Linux.Hosts[0]; h.MemoryBudget != 28<<30 || h.MaxConcurrent != 0 {
		t.Fatalf("a memory budget leaves jobs uncapped: %+v", h)
	}
	for name, s := range map[string]string{
		"neg memory":           "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nmemory_budget=\"-1GiB\"\n",
		"neg keep free":        "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nkeep_free=\"-1GiB\"\n",
		"keep free and budget": "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nkeep_free=\"6GiB\"\nmemory_budget=\"9GiB\"\n",
		"no address":           "[[linux.host]]\nname=\"pc\"\ntargets=[\"*\"]\n",
		"no targets":           "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\n",
		"bad binary":           "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nbinary=\"rw; rm\"\n",
		"neg slots":            "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\nmax_concurrent=-1\n",
		"dup name":             "[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n[[linux.host]]\nname=\"pc\"\naddress=\"pc2\"\ntargets=[\"*\"]\n",
		"bad name":             "[[linux.host]]\nname=\"PC\"\naddress=\"pc\"\ntargets=[\"*\"]\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestMacHosts(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[target]]\norg=\"o\"\nos=[\"linux\",\"macos\"]\n[macos]\nenabled=true\n"
	c, err := Load(write(t, base+"[[macos.host]]\nname=\"mac\"\naddress=\"mac.tail\"\nssh_user=\"me\"\nvm=\"runner-xcode\"\ntargets=[\"o\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	h := c.MacOS.Hosts[0]
	if h.SSHAddr() != "mac.tail:22" || h.Tart != "/opt/homebrew/bin/tart" || h.GuestUID != 501 || h.JobSlots() != 1 || !h.Serves(core.Target{Owner: "o"}) {
		t.Fatalf("defaults %+v", h)
	}
	if h.ToolCacheMax != 0 || h.MinGuestFree != 10<<30 || h.MinHostFree != 20<<30 {
		t.Fatalf("disk defaults %+v", h)
	}
	c, err = Load(write(t, base+"[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\nmax_concurrent=3\ntool_cache_max=\"10GiB\"\ntool_cache_pinned=[\"flutter/custom-*\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.MacOS.Hosts[0]; h.ToolCacheMax != 10<<30 || h.ToolCacheTarget != 8<<30 || h.JobSlots() != 3 || h.ToolCachePinned[0] != "flutter/custom-*" {
		t.Fatalf("tool cache %+v", h)
	}
	for name, s := range map[string]string{
		"target > max":  "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\ntool_cache_max=\"8GiB\"\ntool_cache_target=\"9GiB\"\n",
		"negative jobs": "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\nmax_concurrent=-1\n",
		"too many jobs": "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\nmax_concurrent=17\n",
		"bad pin":       "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\ntool_cache_pinned=[\"a/b/c\"]\n",
		"no hosts":      "",
		"bad vm":        "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"a b\"\ntargets=[\"o\"]\n",
		"no user":       "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nvm=\"v\"\ntargets=[\"o\"]\n",
		"no tgts":       "[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	off := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[target]]\norg=\"o\"\nos=[\"macos\"]\n"
	if _, err := Load(write(t, off)); err == nil {
		t.Error("macos target without [macos] must fail")
	}
}

func TestCostMachine(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[linux.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n"
	if _, err := Load(write(t, base+"[[cost]]\nmatch=\"o/r/w.yml/j\"\nmachine=\"pc\"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(write(t, base+"[[cost]]\nmatch=\"o/r/w.yml/j\"\nmachine=\"local\"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(write(t, base+"[[cost]]\nmatch=\"o/r/w.yml/j\"\nmachine=\"ghost\"\n")); err == nil {
		t.Fatal("unknown machine accepted")
	}
}

func TestLinuxBuildsAndWindowsPackages(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\nimage=\"base:1\"\n"
	c, err := Load(write(t, base+"[[linux.build]]\nname=\"desk\"\npackages=[\"libgtk-3-dev\",\"clang\"]\n[[cost]]\nmatch=\"o/r/w.yml/j\"\nmem=\"1GiB\"\nimage=\"desk\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	tag := c.Linux.ResolveImage("desk")
	df, ok := c.Linux.BuiltImages()[tag]
	if !ok || !strings.HasPrefix(tag, "runner-warden-build/desk:") || !strings.HasPrefix(df, "FROM base:1\n") || !strings.Contains(df, "clang libgtk-3-dev") {
		t.Fatalf("%s %q", tag, df)
	}
	if c.Linux.ResolveImage("ghcr.io/x/y:1") != "ghcr.io/x/y:1" {
		t.Fatal("other refs pass through")
	}
	c.Linux.Image = "base:2"
	if c.Linux.ResolveImage("desk") == tag {
		t.Fatal("a new base must give a new tag")
	}
	for name, s := range map[string]string{
		"bad pkg":   "[[linux.build]]\nname=\"d\"\npackages=[\"gtk; rm -rf /\"]\n",
		"no pkgs":   "[[linux.build]]\nname=\"d\"\n",
		"dup":       "[[linux.build]]\nname=\"d\"\npackages=[\"a\"]\n[[linux.build]]\nname=\"d\"\npackages=[\"b\"]\n",
		"bad winid": "[windows]\nenabled=true\n[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n[[windows.package]]\nid=\"a b\"\n",
		"quote ov":  "[windows]\nenabled=true\n[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n[[windows.package]]\nid=\"X.Y\"\noverride=\"'; evil\"\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestWindowsDirectPackages(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[windows]\nenabled=true\n[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n"
	sha := strings.Repeat("ab", 32)
	ok := "[[windows.package]]\nid=\"rustup\"\nurl=\"https://static.rust-lang.org/rustup-init.exe\"\nsha256=\"" + sha + "\"\nargs=\"-y --profile minimal\"\ncheck=\"%USERPROFILE%\\\\.cargo\\\\bin\\\\rustup.exe\"\n"
	c, err := Load(write(t, base+ok))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Windows.Packages[0]; !p.Direct() || p.SHA256 != sha || p.Check != `%USERPROFILE%\.cargo\bin\rustup.exe` {
		t.Fatalf("%+v", p)
	}
	pkg := func(id, rest string) string { return "[[windows.package]]\nid=\"" + id + "\"\n" + rest }
	for name, s := range map[string]string{
		"http":         pkg("a", "url=\"http://x/a.exe\"\nsha256=\""+sha+"\"\ncheck=\"C:\\\\a\"\n"),
		"short sha":    pkg("a", "url=\"https://x/a.exe\"\nsha256=\"abc\"\ncheck=\"C:\\\\a\"\n"),
		"no check":     pkg("a", "url=\"https://x/a.exe\"\nsha256=\""+sha+"\"\n"),
		"override":     pkg("a", "url=\"https://x/a.exe\"\nsha256=\""+sha+"\"\ncheck=\"C:\\\\a\"\noverride=\"/q\"\n"),
		"sha no url":   pkg("a", "sha256=\""+sha+"\"\n"),
		"quote args":   pkg("a", "url=\"https://x/a.exe\"\nsha256=\""+sha+"\"\ncheck=\"C:\\\\a\"\nargs=\"'; evil\"\n"),
		"listed twice": ok + ok,
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestMacSetupConfig(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n"
	c, err := Load(write(t, base+"[macos]\nsetup = '''\nbrew install rustup\n'''\n"))
	if err != nil || c.MacOS.Setup != "brew install rustup\n" {
		t.Fatalf("%q %v", c.MacOS.Setup, err)
	}
	for name, s := range map[string]string{
		"end line": "[macos]\nsetup = '''\necho hi\n  " + MacSetupEnd + "\nrm -rf ~\n'''\n",
		"too big":  "[macos]\nsetup = \"" + strings.Repeat("x", maxMacSetup+1) + "\"\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestAutoCacheConfig(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n"
	c, err := Load(write(t, base))
	if err != nil || c.AutoCache.Scope != "repo" || !c.AutoCache.On() || c.AutoCache.MaxSize <= 0 {
		t.Fatalf("defaults %+v %v", c.AutoCache, err)
	}
	if c, err := Load(write(t, base+"[auto_cache]\nscope=\"off\"\n")); err != nil || c.AutoCache.On() {
		t.Fatal("off", err)
	}
	if _, err := Load(write(t, base+"[auto_cache]\nscope=\"everyone\"\n")); err == nil {
		t.Fatal("bad scope accepted")
	}
}

func TestVolumeGCIsOptIn(t *testing.T) {
	c, err := Load(write(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	if c.VolumeGC.Enabled || c.VolumeGC.DryRun || len(c.VolumeGC.Keep) != 0 {
		t.Fatalf("volume gc must be off by default: %+v", c.VolumeGC)
	}
	if c.VolumeGC.MinAge.D() != 24*time.Hour {
		t.Fatalf("min_age default: %v", c.VolumeGC.MinAge.D())
	}
	c, err = Load(write(t, sample+"\n[volume_gc]\nenabled = true\nmin_age = \"36h\"\nkeep = [\"my-cache-*\"]\ndry_run = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.VolumeGC.Enabled || !c.VolumeGC.DryRun || c.VolumeGC.MinAge.D() != 36*time.Hour || len(c.VolumeGC.Keep) != 1 {
		t.Fatalf("volume gc parsed: %+v", c.VolumeGC)
	}
}

func TestSharedMachine(t *testing.T) {
	base := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[windows]\nenabled=true\n" +
		"[[windows.host]]\nname=\"pc\"\naddress=\"pc.tail\"\ntargets=[\"*\"]\nmax_concurrent=4\n" +
		"[[linux.host]]\nname=\"pc-wsl\"\naddress=\"pc.tail\"\ntargets=[\"*\"]\nmemory_budget=\"13GiB\"\n" +
		"[[linux.host]]\nname=\"other\"\naddress=\"other\"\ntargets=[\"*\"]\n"
	c, err := Load(write(t, base+"[[shared_machine]]\nname=\"pc\"\nmax_concurrent=4\nhosts=[\"pc\",\"pc-wsl\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m := c.SharedMachines; len(m) != 1 || m[0].MaxConcurrent != 4 || len(m[0].Hosts) != 2 {
		t.Fatalf("%+v", m)
	}
	for name, s := range map[string]string{
		"one host":     "[[shared_machine]]\nname=\"pc\"\nmax_concurrent=4\nhosts=[\"pc\"]\n",
		"unknown host": "[[shared_machine]]\nname=\"pc\"\nmax_concurrent=4\nhosts=[\"pc\",\"nope\"]\n",
		"same host":    "[[shared_machine]]\nname=\"pc\"\nmax_concurrent=4\nhosts=[\"pc\",\"pc\"]\n",
		"cap too low":  "[[shared_machine]]\nname=\"pc\"\nmax_concurrent=1\nhosts=[\"pc\",\"pc-wsl\"]\n",
		"no cap":       "[[shared_machine]]\nname=\"pc\"\nhosts=[\"pc\",\"pc-wsl\"]\n",
		"bad name":     "[[shared_machine]]\nname=\"PC\"\nmax_concurrent=4\nhosts=[\"pc\",\"pc-wsl\"]\n",
		"two machines": "[[shared_machine]]\nname=\"a\"\nmax_concurrent=4\nhosts=[\"pc\",\"pc-wsl\"]\n[[shared_machine]]\nname=\"b\"\nmax_concurrent=4\nhosts=[\"pc-wsl\",\"other\"]\n",
		"dup name":     "[[shared_machine]]\nname=\"a\"\nmax_concurrent=4\nhosts=[\"pc\",\"pc-wsl\"]\n[[shared_machine]]\nname=\"a\"\nmax_concurrent=4\nhosts=[\"other\",\"pc\"]\n",
	} {
		if _, err := Load(write(t, base+s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// Repos name catalogue entries; the host config owns what they install.
func TestToolCatalogue(t *testing.T) {
	win := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[windows]\nenabled=true\n[[windows.host]]\nname=\"pc\"\naddress=\"pc\"\ntargets=[\"*\"]\n"
	c, err := Load(write(t, win+"[[windows.package]]\nid=\"Python.Python.3.12\"\nname=\"python\"\non_demand=true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Windows.Packages[0]; p.RepoName() != "python" || !p.OnDemand {
		t.Fatalf("%+v", p)
	}
	mac := `prefix="my-ci"` + "\n[limits]\nmemory_budget=\"1GiB\"\n[linux]\nenabled=true\n[[target]]\norg=\"o\"\nos=[\"linux\",\"macos\"]\n[macos]\nenabled=true\n[[macos.host]]\nname=\"mac\"\naddress=\"m\"\nssh_user=\"me\"\nvm=\"v\"\ntargets=[\"o\"]\n"
	mpkg := func(name, check, script string) string {
		return "[[macos.package]]\nname=\"" + name + "\"\ncheck=\"" + check + "\"\nscript=\"" + script + "\"\non_demand=true\n"
	}
	c, err = Load(write(t, mac+mpkg("rustup", "~/.cargo/bin/rustup", "brew install rustup")))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.MacOS.Packages[0]; p.Name != "rustup" || !p.OnDemand || p.Check != "~/.cargo/bin/rustup" {
		t.Fatalf("%+v", p)
	}
	for name, s := range map[string]string{
		"win name twice":  win + "[[windows.package]]\nid=\"A.B\"\nname=\"x\"\n[[windows.package]]\nid=\"C.D\"\nname=\"x\"\n",
		"win bad name":    win + "[[windows.package]]\nid=\"A.B\"\nname=\"a b\"\n",
		"mac no name":     mac + mpkg("", "~/x", "true"),
		"mac name twice":  mac + mpkg("a", "~/x", "true") + mpkg("a", "~/y", "true"),
		"mac no check":    mac + mpkg("a", "", "true"),
		"mac quote check": mac + mpkg("a", "~/x'; rm -rf ~", "true"),
		"mac no script":   mac + mpkg("a", "~/x", ""),
		"mac heredoc end": mac + "[[macos.package]]\nname=\"a\"\ncheck=\"~/x\"\nscript=\"\"\"\n" + MacSetupEnd + "\n\"\"\"\n",
	} {
		if _, err := Load(write(t, s)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTargetExclusion(t *testing.T) {
	v := WindowsVM{Targets: []string{"o", "!o/big", "p/app"}}
	for _, tc := range []struct {
		t    core.Target
		want bool
	}{
		{core.Target{Owner: "o"}, true}, // the org lane
		{core.Target{Owner: "o", Repo: "small"}, true},
		{core.Target{Owner: "o", Repo: "big"}, false},
		{core.Target{Owner: "p", Repo: "app"}, true},
		{core.Target{Owner: "p", Repo: "other"}, false},
	} {
		if got := v.Serves(tc.t); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.t, got, tc.want)
		}
	}
	if (WindowsVM{Targets: []string{"!o/big", "*"}}).Serves(core.Target{Owner: "o", Repo: "big"}) {
		t.Error("an exclusion wins whatever the order")
	}
}
