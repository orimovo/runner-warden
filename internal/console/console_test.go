package console

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	tl    = "0f6e5a1c-1111-4c3a-9b1e-2a6f0c7d9e01"
	step1 = "3a2b1c0d-aaaa-4c3a-9b1e-2a6f0c7d9e02"
	step2 = "4b3c2d1e-bbbb-4c3a-9b1e-2a6f0c7d9e03"
)

func page(id string, n int) string { return tl + "_" + id + "_" + strconv.Itoa(n) + ".log" }

func TestSectionsGroupsByStepInStartOrder(t *testing.T) {
	files := []File{
		{Name: page(step2, 1), Data: []byte("2026-12-10T10:00:09.0000000Z ##[group]Run go test ./...\n2026-12-10T10:00:10.5000000Z \x1b[32mok\x1b[0m  pkg 0.4s\n")},
		{Name: page(step1, 1), Data: []byte("2026-12-10T10:00:01.0000000Z Syncing repository\r\n2026-12-10T10:00:02.0000000Z HEAD is now at 3f9c2e1\r\n")},
	}
	for i := range files {
		files[i].Size = int64(len(files[i].Data))
	}
	got := Sections(files)
	if len(got) != 2 || got[0].ID != step1 || got[1].ID != step2 {
		t.Fatalf("order: %+v", got)
	}
	if want := time.Date(2026, 12, 10, 10, 0, 1, 0, time.UTC); !got[0].StartedAt.Equal(want) {
		t.Fatalf("started_at %v", got[0].StartedAt)
	}
	if strings.Join(got[1].Lines, "|") != "##[group]Run go test ./...|ok  pkg 0.4s" {
		t.Fatalf("lines (timestamps and colours stripped): %q", got[1].Lines)
	}
	if got[0].Truncated || got[1].Truncated {
		t.Fatal("nothing was cut")
	}
}

func TestSectionsDropsAPartialFirstLineAndKeepsTheNewest(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxLines+50; i++ {
		b.WriteString("2026-12-10T10:00:00Z line\n")
	}
	data := "tial line\n" + b.String()
	got := Sections([]File{{Name: page(step1, 2), Size: int64(len(data)) + 1000, Data: []byte(data)}})
	if len(got) != 1 || len(got[0].Lines) != MaxLines || !got[0].Truncated {
		t.Fatalf("got %d lines, truncated %v", len(got[0].Lines), got[0].Truncated)
	}
	if got[0].Lines[0] != "line" {
		t.Fatalf("partial first line kept: %q", got[0].Lines[0])
	}
}

func TestClipKeepsValidUTF8(t *testing.T) {
	long := strings.Repeat("é", MaxLine+10)
	if c := clip(long); len([]rune(c)) != MaxLine+1 || !strings.HasSuffix(c, "…") {
		t.Fatalf("clip: %d runes", len([]rune(c)))
	}
	if c := clip("bad \xff byte"); c != "bad � byte" {
		t.Fatalf("clip: %q", c)
	}
}

func TestReadDirAndShScriptAgree(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadDir(filepath.Join(dir, "missing")); err != nil || got != nil {
		t.Fatalf("missing dir: %v %v", got, err)
	}
	write := func(name, body string, at time.Time) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write(page(step1, 1), "2026-12-10T10:00:01Z first\n", now.Add(-time.Minute))
	write(page(step2, 1), "2026-12-10T10:00:09Z second\n", now)
	write("Worker_20261210.log", "not a page\n", now) // matched by .log, kept with its name as id
	local, err := ReadDir(dir)
	if err != nil || len(local) != 3 {
		t.Fatalf("ReadDir: %v %v", local, err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	out, err := exec.Command("sh", "-c", ShScript(`"`+dir+`"`)).Output()
	if err != nil {
		t.Fatal(err)
	}
	remote := Split(out)
	if len(remote) != 3 {
		t.Fatalf("Split: %+v", remote)
	}
	a, b := Sections(local), Sections(remote)
	if len(a) != len(b) {
		t.Fatalf("local %+v remote %+v", a, b)
	}
	for i := range a {
		if a[i].ID != b[i].ID || strings.Join(a[i].Lines, "\n") != strings.Join(b[i].Lines, "\n") {
			t.Fatalf("section %d: local %+v remote %+v", i, a[i], b[i])
		}
	}
}

func TestShScriptWithNoPagesPrintsNothing(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	out, err := exec.Command("sh", "-c", ShScript(`"`+filepath.Join(t.TempDir(), "none")+`"`)).Output()
	if err != nil || len(out) != 0 || Split(out) != nil {
		t.Fatalf("%q %v", out, err)
	}
}
