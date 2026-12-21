package winvm

import (
	"strings"
	"testing"
)

func TestToolCacheOutlivesTheJob(t *testing.T) {
	j := jobPaths{Runner: "home-ci-h-1", RunnerDir: `C:\actions-runner`, WorkRoot: `C:\rw`}
	tc := j.ToolCache()
	if strings.HasPrefix(strings.ToLower(tc), strings.ToLower(j.Dir())) {
		t.Fatalf("tool cache %s is inside the per-job dir %s, which cleanup deletes", tc, j.Dir())
	}
	if !strings.Contains(j.taskCmd(), `set "RUNNER_TOOL_CACHE=`+tc+`"`) {
		t.Fatal("runner does not get the persistent tool cache")
	}
	if !strings.Contains(startJobScript(j, "Interactive", false, 0), tc) {
		t.Fatal("tool cache dir is not created before the job")
	}
	if strings.Contains(cleanupScript(j, true), tc) {
		t.Fatal("cleanup must not touch the tool cache")
	}
}

func TestGitBashBeforeSystem32(t *testing.T) {
	cmd := jobPaths{Runner: "r", RunnerDir: `C:\actions-runner`, WorkRoot: `C:\rw`}.taskCmd()
	path := strings.Index(cmd, `set "PATH=%ProgramFiles%\Git\bin;%PATH%"`)
	if path < 0 || path > strings.Index(cmd, "run.cmd") {
		t.Fatal("Git's bin must lead PATH before the runner starts")
	}
}

func TestWorkFolderGoesWithTheJobByDefault(t *testing.T) {
	j := jobPaths{Runner: "home-ci-h-1", RunnerDir: `C:\actions-runner`, WorkRoot: `C:\rw`}
	if !strings.HasPrefix(j.WorkFolder(), j.Dir()+`\`) {
		t.Fatalf("work folder %s is outside the per-job dir %s", j.WorkFolder(), j.Dir())
	}
}

func TestKeptWorkFolderOutlivesTheJob(t *testing.T) {
	a := jobPaths{Runner: "home-ci-h-1", RunnerDir: `C:\actions-runner`, WorkRoot: `C:\rw`, KeepWork: true}
	b := a
	b.Runner = "home-ci-h-2"
	if a.WorkFolder() != b.WorkFolder() {
		t.Fatalf("two jobs of one slot got different work folders: %s, %s", a.WorkFolder(), b.WorkFolder())
	}
	if strings.HasPrefix(strings.ToLower(a.WorkFolder()), strings.ToLower(a.Dir())) {
		t.Fatalf("kept work folder %s is inside the per-job dir %s, which cleanup deletes", a.WorkFolder(), a.Dir())
	}
	if a.WorkFolder() == a.ToolCache() {
		t.Fatal("the work folder and the tool cache share a dir")
	}
	if !strings.Contains(startJobScript(a, "Interactive", false, 0), a.WorkFolder()) {
		t.Fatal("kept work folder is not created before the job")
	}
	// Cleanup names the folder only to find stray processes, never to remove it.
	for _, line := range strings.Split(cleanupScript(a, true), "\n") {
		if strings.Contains(line, "Remove-Item") && strings.Contains(line, a.WorkFolder()) {
			t.Fatalf("cleanup removes the kept work folder: %s", line)
		}
	}
	if !strings.Contains(a.killSnippet(0), a.WorkFolder()+`\`) {
		t.Fatal("processes started from the kept work folder are not swept")
	}
}
