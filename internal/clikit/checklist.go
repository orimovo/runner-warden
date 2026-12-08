// Code synced from orimovo/standards@e45ccd948393 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"fmt"
	"strings"

	"golang.org/x/term"
)

// Check is one checklist row. A Header row is a group title (a host, say)
// and can't be ticked. Detail sits right of the label (a size); Tag after
// it (auto, review, asks you) in TagColor.
type Check struct {
	Label    string
	Detail   string
	Tag      string
	TagColor RGB
	Checked  bool
	Header   bool
}

// Checklist lets the person tick rows and returns the rows with Checked
// set as they left them. Keys: arrows or j/k move, space ticks, a ticks
// every row whose Tag is the first row's default tag ("auto" rows, by
// convention), n clears, Enter accepts, q or Esc cancels. summary, when
// set, is redrawn under the rows after every change (e.g. the selected
// total).
func Checklist(p Profile, title string, rows []Check, summary func([]Check) string) ([]Check, error) {
	if !p.Interactive {
		return nil, ErrNotInteractive
	}
	rows = append([]Check(nil), rows...)
	fd := int(p.In.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer term.Restore(fd, old) //nolint:errcheck // best effort on the way out
	fmt.Fprint(p.Out, "\x1b[?25l")
	defer fmt.Fprint(p.Out, "\x1b[?25h")

	selectable := func(i int) bool { return i >= 0 && i < len(rows) && !rows[i].Header }
	cur := 0
	for !selectable(cur) && cur < len(rows) {
		cur++
	}
	if cur == len(rows) {
		return rows, nil
	}
	move := func(d int) {
		for i := cur + d; i >= 0 && i < len(rows); i += d {
			if selectable(i) {
				cur = i
				return
			}
		}
	}
	lw := 0
	for _, r := range rows {
		if !r.Header {
			lw = max(lw, visibleWidth(r.Label))
		}
	}
	box := func(on bool) string {
		switch {
		case on && p.Unicode:
			return p.Paint(Palette.Accent, "[✓]")
		case on:
			return p.Paint(Palette.Accent, "[x]")
		}
		return p.Paint(Palette.Muted, "[ ]")
	}
	drawn := 0
	draw := func() {
		if drawn > 0 {
			fmt.Fprintf(p.Out, "\x1b[%dA", drawn)
		}
		lines := []string{"  " + title, ""}
		for i, r := range rows {
			if r.Header {
				if i > 0 {
					lines = append(lines, "")
				}
				lines = append(lines, "  "+r.Label)
				continue
			}
			mark := "  "
			if i == cur {
				mark = p.Mark("pick") + " "
			}
			label := pad(r.Label, lw+2)
			if i == cur {
				label = p.Highlight(label)
			}
			line := "  " + mark + box(r.Checked) + " " + label + " " + pad(r.Detail, 10)
			if r.Tag != "" {
				line += "  " + p.Paint(r.TagColor, r.Tag)
			}
			lines = append(lines, line)
		}
		lines = append(lines, "")
		if summary != nil {
			lines = append(lines, "  "+summary(rows))
		}
		keys := "↑↓ move   space tick   a tick auto   n none   enter go   q quit"
		if !p.Unicode {
			keys = "up/down move   space tick   a tick auto   n none   enter go   q quit"
		}
		lines = append(lines, "  "+p.Paint(Palette.Muted, keys))
		for i, l := range lines {
			fmt.Fprint(p.Out, "\r\x1b[2K"+l)
			if i < len(lines)-1 {
				fmt.Fprint(p.Out, "\r\n")
			}
		}
		fmt.Fprint(p.Out, "\x1b[J")
		drawn = len(lines) - 1
	}
	finish := func() { fmt.Fprint(p.Out, "\r\n") }

	buf := make([]byte, 8)
	draw()
	for {
		n, err := p.In.Read(buf)
		if err != nil || n == 0 {
			finish()
			return nil, ErrCancelled
		}
		switch k := string(buf[:n]); k {
		case "\x1b[A", "k":
			move(-1)
		case "\x1b[B", "j":
			move(1)
		case " ", "x":
			rows[cur].Checked = !rows[cur].Checked
		case "a":
			for i := range rows {
				if !rows[i].Header && strings.EqualFold(rows[i].Tag, "auto") {
					rows[i].Checked = true
				}
			}
		case "n":
			for i := range rows {
				rows[i].Checked = false
			}
		case "\r", "\n":
			finish()
			return rows, nil
		case "q", "\x1b", "\x03":
			finish()
			return nil, ErrCancelled
		}
		draw()
	}
}
