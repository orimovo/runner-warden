package toolchain

import (
	"slices"
	"strings"
	"testing"
)

func TestParseRustToml(t *testing.T) {
	r, err := ParseRust([]byte("[toolchain]\nchannel = \"1.91.1\"\nprofile = \"minimal\"\ncomponents = [\"rustfmt\", \"clippy\", \"rustfmt\"]\ntargets = [\"x86_64-unknown-linux-musl\"]\n"))
	if err != nil || r == nil {
		t.Fatalf("got %v, %v", r, err)
	}
	if r.Channel != "1.91.1" || r.Profile != "minimal" || !slices.Equal(r.Components, []string{"clippy", "rustfmt"}) || !slices.Equal(r.Targets, []string{"x86_64-unknown-linux-musl"}) {
		t.Fatalf("got %+v", r)
	}
	want := []string{"toolchain", "install", "1.91.1", "--no-self-update", "--profile", "minimal", "--component", "clippy", "--component", "rustfmt", "--target", "x86_64-unknown-linux-musl"}
	if !slices.Equal(r.InstallArgs(), want) {
		t.Fatalf("args %v", r.InstallArgs())
	}
}

func TestParseRustKeyIgnoresOrder(t *testing.T) {
	a, _ := ParseRust([]byte("[toolchain]\nchannel = \"stable\"\ncomponents = [\"clippy\", \"rustfmt\"]\n"))
	b, _ := ParseRust([]byte("[toolchain]\nchannel = \"stable\"\ncomponents = [\"rustfmt\", \"clippy\"]\n"))
	c, _ := ParseRust([]byte("[toolchain]\nchannel = \"stable\"\ncomponents = [\"rustfmt\"]\n"))
	if a.Key() != b.Key() || a.Key() == c.Key() || !strings.HasPrefix(a.Key(), "stable-") {
		t.Fatalf("keys %s %s %s", a.Key(), b.Key(), c.Key())
	}
}

func TestParseRustLegacyAndEmpty(t *testing.T) {
	if r, err := ParseRust([]byte("nightly-2026-01-02\n")); err != nil || r.Channel != "nightly-2026-01-02" {
		t.Fatalf("legacy: %v %v", r, err)
	}
	for _, in := range []string{"", "  \n", "[toolchain]\npath = \"/opt/rust\"\n"} {
		if r, err := ParseRust([]byte(in)); r != nil || err != nil {
			t.Fatalf("%q: want nothing to install, got %v %v", in, r, err)
		}
	}
}

func TestParseRustRefusesUnsafeValues(t *testing.T) {
	for _, in := range []string{
		"[toolchain]\nchannel = \"--help\"\n",
		"[toolchain]\nchannel = \"1.91.1; rm -rf /\"\n",
		"[toolchain]\nchannel = \"../../etc\"\n",
		"[toolchain]\nchannel = \"my-custom\"\n",
		"[toolchain]\nchannel = \"1.91.1-x86_64-unknown-linux-gnu\"\n",
		"[toolchain]\nchannel = \"stable\"\nprofile = \"--force\"\n",
		"[toolchain]\nchannel = \"stable\"\ncomponents = [\"--force\"]\n",
		"[toolchain]\nchannel = \"stable\"\ncomponents = [\"a b\"]\n",
		"[toolchain]\nchannel = \"stable\"\ntargets = [\"-x\"]\n",
		"[toolchain]\nchannel = \"stable\"\ntargets = [\"x86_64/../../y\"]\n",
		"--version",
		"[toolchain\n",
		strings.Repeat("a", maxFileSize+1),
	} {
		if r, err := ParseRust([]byte(in)); err == nil {
			t.Errorf("%q: want error, got %+v", in, r)
		}
	}
	many := "[toolchain]\nchannel = \"stable\"\ncomponents = [" + strings.Repeat("\"c\",", maxList+1) + "]\n"
	if _, err := ParseRust([]byte(many)); err == nil {
		t.Error("too many components accepted")
	}
}
