// Package console reads the console output of the job a runner is running,
// for runner-warden Cloud's job view.
//
// The Actions runner writes each step's output to _diag/pages as
// <timeline id>_<record id>_<page>.log, one line per output line behind a
// timestamp, with registered secrets already masked. A page is uploaded to
// GitHub and deleted once it is full or its step ends, so what is there is
// mostly the step running now. This package tails those files (locally, or
// in a guest through a script) and turns them into sections, one per step.
package console

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits on what is read and sent.
const (
	FileTail = 64 << 10 // bytes read from the end of each page
	MaxFiles = 12       // newest pages read
	MaxLines = 300      // lines sent in all, newest kept
	MaxLine  = 500      // characters a line keeps
)

// Mark starts each file in a script's output: Mark, name, space, size, newline.
const Mark = "\x1erw-console "

// File is the tail of one page file. Size is the whole file's, so a tail
// that starts mid-line can drop its first, partial, line.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Data []byte `json:"data"`
}

// Section is one step's output as far as it is on the host: ID is the
// runner's timeline record id for the step, StartedAt its first line's time.
type Section struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"started_at,omitzero"`
	Lines     []string  `json:"lines"`
	// Truncated is set when older lines of the step were left out.
	Truncated bool `json:"truncated,omitempty"`
}

// ReadDir tails the newest pages in dir (a runner's _diag/pages). A missing
// dir is no output yet, not an error.
func ReadDir(dir string) ([]File, error) {
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type page struct {
		name string
		at   time.Time
		size int64
	}
	var pages []page
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		pages = append(pages, page{e.Name(), info.ModTime(), info.Size()})
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].at.After(pages[j].at) })
	if len(pages) > MaxFiles {
		pages = pages[:MaxFiles]
	}
	var out []File
	for _, p := range pages {
		data, err := tailFile(filepath.Join(dir, p.name), FileTail)
		if err != nil {
			continue // uploaded and deleted since the listing
		}
		out = append(out, File{Name: p.name, Size: p.size, Data: data})
	}
	return out, nil
}

func tailFile(path string, n int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // a page in the runner dir this host made
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > n {
		if _, err := f.Seek(-n, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, n))
}

// ShScript prints the newest pages' tails in a POSIX shell. pages is a shell
// expression for the pages directory, already quoted.
func ShScript(pages string) string {
	return `P=` + pages + `
[ -d "$P" ] || exit 0
ls -t "$P" 2>/dev/null | grep '\.log$' | head -n ` + strconv.Itoa(MaxFiles) + ` | while IFS= read -r f; do
  s=$(wc -c < "$P/$f" 2>/dev/null) || continue
  printf '` + `\036rw-console %s %s\n' "$f" "$(echo $s)"
  tail -c ` + strconv.Itoa(FileTail) + ` "$P/$f" 2>/dev/null
  echo
done
`
}

// PSScript does what ShScript does in PowerShell. pages is a PowerShell
// expression for the pages directory, already quoted.
func PSScript(pages string) string {
	return `$P = ` + pages + `
if (-not (Test-Path -LiteralPath $P)) { exit 0 }
$out = [Console]::OpenStandardOutput()
$enc = New-Object System.Text.UTF8Encoding $false
Get-ChildItem -LiteralPath $P -Filter *.log -File -ErrorAction SilentlyContinue | Sort-Object LastWriteTime -Descending | Select-Object -First ` + strconv.Itoa(MaxFiles) + ` | ForEach-Object {
  try {
    $fs = [IO.File]::Open($_.FullName, 'Open', 'Read', 'ReadWrite,Delete')
    $n = [Math]::Min($fs.Length, ` + strconv.Itoa(FileTail) + `)
    [void]$fs.Seek(-$n, 'End')
    $buf = New-Object byte[] $n
    $got = $fs.Read($buf, 0, $n)
    $head = $enc.GetBytes([char]0x1e + 'rw-console ' + $_.Name + ' ' + $fs.Length + [char]10)
    $fs.Close()
    $out.Write($head, 0, $head.Length); $out.Write($buf, 0, $got); $out.WriteByte(10)
  } catch { }
}
$out.Flush()
`
}

// Split reads a script's output back into files.
func Split(out []byte) []File {
	var files []File
	for _, part := range bytes.Split(out, []byte(Mark))[1:] {
		head, data, _ := bytes.Cut(part, []byte("\n"))
		name, size, _ := strings.Cut(string(head), " ")
		n, _ := strconv.ParseInt(strings.TrimSpace(size), 10, 64)
		files = append(files, File{Name: strings.TrimSpace(name), Size: n, Data: bytes.TrimSuffix(data, []byte("\n"))})
	}
	return files
}

// pageName is <timeline id>_<record id>_<page>.log.
var pageName = regexp.MustCompile(`^([0-9a-fA-F-]{36})_([0-9a-fA-F-]{36})_(\d+)\.log$`)

// ansi is a terminal colour or cursor sequence.
var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// Sections groups pages by step, in the order the steps started, keeping
// the newest MaxLines lines in all.
func Sections(files []File) []Section {
	type part struct {
		page  int
		lines []string
		cut   bool
	}
	byID := map[string][]part{}
	for _, f := range files {
		id, page := f.Name, 0
		if m := pageName.FindStringSubmatch(f.Name); m != nil {
			id = strings.ToLower(m[2])
			page, _ = strconv.Atoi(m[3])
		}
		text := string(f.Data)
		cut := f.Size > int64(len(f.Data))
		if cut {
			// The tail starts mid-line: drop that partial line.
			if i := strings.IndexByte(text, '\n'); i >= 0 {
				text = text[i+1:]
			}
		}
		text = strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
		var lines []string
		if text != "" {
			lines = strings.Split(text, "\n")
		}
		byID[id] = append(byID[id], part{page, lines, cut})
	}
	var out []Section
	for id, parts := range byID {
		sort.Slice(parts, func(i, j int) bool { return parts[i].page < parts[j].page })
		s := Section{ID: id}
		for i, p := range parts {
			if p.cut || (i == 0 && p.page > 1) {
				s.Truncated = true
			}
			for _, l := range p.lines {
				at, text := stamp(l)
				if s.StartedAt.IsZero() && !at.IsZero() {
					s.StartedAt = at
				}
				s.Lines = append(s.Lines, clip(text))
			}
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].StartedAt, out[j].StartedAt
		if a.Equal(b) {
			return out[i].ID < out[j].ID
		}
		return a.Before(b)
	})
	// Keep the newest lines: trim from the oldest sections first.
	total := 0
	for _, s := range out {
		total += len(s.Lines)
	}
	for i := 0; total > MaxLines && i < len(out); i++ {
		drop := min(total-MaxLines, len(out[i].Lines))
		out[i].Lines = out[i].Lines[drop:]
		out[i].Truncated = out[i].Truncated || drop > 0
		total -= drop
	}
	kept := out[:0]
	for _, s := range out {
		if len(s.Lines) > 0 || !s.Truncated {
			kept = append(kept, s)
		}
	}
	return kept
}

// stamp splits a page line into its timestamp and text.
func stamp(line string) (time.Time, string) {
	ts, text, ok := strings.Cut(line, " ")
	if !ok || len(ts) < 20 || ts[len(ts)-1] != 'Z' || ts[4] != '-' {
		return time.Time{}, line
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, line
	}
	return at.UTC(), text
}

// clip strips terminal sequences and keeps MaxLine characters of valid UTF-8.
func clip(s string) string {
	s = ansi.ReplaceAllString(s, "")
	s = strings.ToValidUTF8(s, "�")
	if utf8.RuneCountInString(s) <= MaxLine {
		return s
	}
	r := []rune(s)
	return string(r[:MaxLine]) + "…"
}
