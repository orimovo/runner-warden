package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadWith(t *testing.T, linux string) (*Config, error) {
	t.Helper()
	return Load(write(t, strings.Replace(sample, "[linux]\nenabled = true\n", "[linux]\nenabled = true\n"+linux, 1)))
}

func TestRunnerImageDefaultsToGitHubs(t *testing.T) {
	c, err := loadWith(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Linux.Image != DefaultLinuxImage || c.Linux.RunnerImage() != DefaultLinuxImage || len(c.Linux.BuiltImages()) != 0 {
		t.Fatalf("image %q runner %q builds %v", c.Linux.Image, c.Linux.RunnerImage(), c.Linux.BuiltImages())
	}
	c, err = loadWith(t, `image = "ghcr.io/me/runner:1"`+"\n")
	if err != nil || c.Linux.RunnerImage() != "ghcr.io/me/runner:1" {
		t.Fatalf("a named image is used as it is: %v %v", c, err)
	}
}

func TestBaseIsWrappedWithTheRunner(t *testing.T) {
	c, err := loadWith(t, `base = "ubuntu:24.04"`+"\n")
	if err != nil {
		t.Fatal(err)
	}
	tag := c.Linux.RunnerImage()
	df, ok := c.Linux.BuiltImages()[tag]
	if c.Linux.Image != "" || !ok || !strings.HasPrefix(df, "FROM ubuntu:24.04\n") {
		t.Fatalf("image %q tag %q dockerfile %q", c.Linux.Image, tag, df)
	}
	if !strings.Contains(df, "actions-runner-linux-") || !strings.Contains(df, "useradd -m -u 1001 ") || !strings.HasSuffix(df, "WORKDIR /home/runner\n") {
		t.Fatalf("dockerfile lacks the runner, its user or its home:\n%s", df)
	}
	// The tag follows the Dockerfile: another base or a pinned runner is another image.
	other, _ := loadWith(t, `base = "debian:12"`+"\n")
	pinned, err := loadWith(t, "base = \"ubuntu:24.04\"\nrunner_version = \"v2.330.0\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if other.Linux.RunnerImage() == tag || pinned.Linux.RunnerImage() == tag {
		t.Fatal("tags must differ with the base and the runner version")
	}
	if !strings.Contains(pinned.Linux.BuiltImages()[pinned.Linux.RunnerImage()], "ARG RUNNER_VERSION=2.330.0\n") {
		t.Fatal("runner_version must reach the Dockerfile without its v")
	}
	// A [[linux.build]] sits on top of the wrapped image.
	c.Linux.Builds = []LinuxBuild{{Name: "desk", Packages: []string{"libgtk-3-dev"}}}
	found := false
	for _, d := range c.Linux.BuiltImages() {
		found = found || strings.HasPrefix(d, "FROM "+tag+"\n")
	}
	if !found || len(c.Linux.BuiltImages()) != 2 {
		t.Fatalf("builds %v", c.Linux.BuiltImages())
	}
}

func TestDockerfileIsBuilt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(p, []byte("FROM ghcr.io/actions/actions-runner:latest\nRUN true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadWith(t, `dockerfile = "`+p+`"`+"\n")
	if err != nil {
		t.Fatal(err)
	}
	tag := c.Linux.RunnerImage()
	if c.Linux.BuiltImages()[tag] != "FROM ghcr.io/actions/actions-runner:latest\nRUN true\n" {
		t.Fatalf("builds %v", c.Linux.BuiltImages())
	}
	if err := os.WriteFile(p, []byte("FROM ghcr.io/actions/actions-runner:latest\nRUN false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = loadWith(t, `dockerfile = "`+p+`"`+"\n")
	if err != nil || c.Linux.RunnerImage() == tag {
		t.Fatalf("an edited Dockerfile is another image: %v", err)
	}
	tag = c.Linux.RunnerImage()
	// Saving keeps the choice and does not write an image beside it.
	out := filepath.Join(t.TempDir(), "config.toml")
	if err := c.Save(out); err != nil {
		t.Fatal(err)
	}
	back, err := Load(out)
	if err != nil || back.Linux.Dockerfile != p || back.Linux.Image != "" || back.Linux.RunnerImage() != tag {
		t.Fatalf("round trip: dockerfile %q image %q err %v", back.Linux.Dockerfile, back.Linux.Image, err)
	}
}

func TestSetRunnerImageBeforeTheFileExists(t *testing.T) {
	c, err := loadWith(t, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Linux.SetRunnerImage("", "", "/etc/runner-warden/x/Dockerfile", "FROM a\n")
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Linux.Image != "" || c.Linux.BuiltImages()[c.Linux.RunnerImage()] != "FROM a\n" {
		t.Fatalf("image %q builds %v", c.Linux.Image, c.Linux.BuiltImages())
	}
}

func TestRunnerImageRejects(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(empty, []byte("# FROM somewhere\nRUN true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lower := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(lower, []byte("# FROM nothing\nfrom ubuntu:24.04\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWith(t, "dockerfile = \""+lower+"\"\n"); err != nil {
		t.Fatalf("a lower-case from is a FROM line: %v", err)
	}
	open := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(open, []byte("FROM a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o666); err != nil { //nolint:gosec // the point of the test
		t.Fatal(err)
	}
	for name, linux := range map[string]string{
		"writable by all":  "dockerfile = \"" + open + "\"\n",
		"comment only":     "dockerfile = \"" + empty + "\"\n",
		"two ways":         "image = \"a\"\nbase = \"b\"\n",
		"base injection":   "base = \"ubuntu\\nRUN id\"\n",
		"base with spaces": "base = \"ubuntu AS x\"\n",
		"runner version":   "base = \"ubuntu\"\nrunner_version = \"latest; id\"\n",
		"relative path":    "dockerfile = \"Dockerfile\"\n",
		"missing file":     "dockerfile = \"/nonexistent/Dockerfile\"\n",
	} {
		if _, err := loadWith(t, linux); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
