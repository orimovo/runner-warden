package registryauth

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/docker/api/types/registry"
)

func TestHosts(t *testing.T) {
	for in, want := range map[string]string{
		"ghcr.io": "ghcr.io", "https://GHCR.io/": "ghcr.io", "ghcr.io/my-org": "ghcr.io",
		"index.docker.io": "docker.io", "docker.io": "docker.io", "registry.example.com:5000": "registry.example.com:5000",
	} {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
	for ref, want := range map[string]string{
		"ubuntu:24.04": "docker.io", "library/debian": "docker.io", "ghcr.io/o/img:1": "ghcr.io",
		"registry.example.com:5000/a/b@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": "registry.example.com:5000",
		"Not An Image": "",
	} {
		if got := HostOf(ref); got != want {
			t.Errorf("HostOf(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestStoreRoundTripIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inst", FileName)
	s, err := Load(path)
	if err != nil || len(s) != 0 {
		t.Fatalf("a missing file is an empty store: %v %v", s, err)
	}
	s["ghcr.io"] = Entry{Username: "u", Password: "p"}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", st.Mode().Perm(), err)
	}
	// A second save replaces the file and leaves no temp file behind.
	s["docker.io"] = Entry{Username: "d", Password: "q"}
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || len(got) != 2 || got["ghcr.io"] != s["ghcr.io"] {
		t.Fatalf("got %v err %v", got.Hosts(), err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("a corrupt store must error")
	}
}

func TestPullAndBuildAuth(t *testing.T) {
	s := Store{"ghcr.io": {Username: "u", Password: "p"}, "docker.io": {Username: "d", Password: "q"}}
	if got := s.PullAuth("quay.io/o/img"); got != "" {
		t.Fatalf("no sign-in means an anonymous pull, got %q", got)
	}
	if got := (Store)(nil).PullAuth("ghcr.io/o/img"); got != "" {
		t.Fatalf("a nil store is anonymous, got %q", got)
	}
	raw, err := base64.URLEncoding.DecodeString(s.PullAuth("ghcr.io/o/img:1"))
	if err != nil {
		t.Fatal(err)
	}
	var ac registry.AuthConfig
	if err := json.Unmarshal(raw, &ac); err != nil || ac.Username != "u" || ac.Password != "p" || ac.ServerAddress != "ghcr.io" {
		t.Fatalf("auth %+v err %v", ac, err)
	}
	if s.PullAuth("ubuntu:24.04") == "" {
		t.Fatal("a Docker Hub sign-in covers short names")
	}
	b := s.BuildAuth()
	if len(b) != 2 || b["ghcr.io"].Username != "u" || b[hubKey].Username != "d" {
		t.Fatalf("build auth %v", b)
	}
	if (Store{}).BuildAuth() != nil {
		t.Fatal("no sign-ins, no build auth")
	}
}

func TestWithGitHubToken(t *testing.T) {
	if got := (Store{}).WithGitHubToken("tok"); got[GHCR].Password != "tok" || got[GHCR].Username != "token" {
		t.Fatalf("default: %+v", got)
	}
	own := Store{GHCR: {Username: "me", Password: "pat"}}
	if got := own.WithGitHubToken("tok"); got[GHCR].Password != "pat" {
		t.Fatal("a stored ghcr.io sign-in must win")
	}
	if got := (Store{}).WithGitHubToken(""); len(got) != 0 {
		t.Fatal("no token, no sign-in")
	}
	var none Store
	if got := none.WithGitHubToken("tok"); got.PullAuth("ghcr.io/me/r:1") == "" || got.PullAuth("docker.io/x:1") != "" {
		t.Fatal("token only for ghcr.io")
	}
}
