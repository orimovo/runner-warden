// Code synced from orimovo/standards@43a3bdf74369 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"fmt"
	"os"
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
	// The list gets a screen of its own (the menu's, when it runs inside
	// one): every frame is drawn from the top, cut to the width, and rows
	// scroll, so a long list or long rows never wrap and smear the redraw.
	if !InScreen() {
		fmt.Fprint(p.Out, "\x1b[?1049h")
	}
	top := 0
	draw := func() {
		w, h := outSize(p)
		var lines []string
		lines, top = checklistFrame(p, title, rows, cur, top, w, h, summary)
		var b strings.Builder
		b.WriteString("\x1b[H")
		for i, l := range lines {
			b.WriteString(l + "\x1b[K")
			if i < len(lines)-1 {
				b.WriteString("\r\n")
			}
		}
		b.WriteString("\x1b[J")
		fmt.Fprint(p.Out, b.String())
	}
	finish := func() {
		if InScreen() {
			fmt.Fprint(p.Out, "\x1b[H\x1b[2J")
		} else {
			fmt.Fprint(p.Out, "\x1b[?1049l")
		}
	}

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
			if summary != nil {
				fmt.Fprintf(p.Out, "  %s\r\n", summary(rows))
			}
			return rows, nil
		case "q", "\x1b", "\x03":
			finish()
			return nil, ErrCancelled
		}
		draw()
	}
}

// outSize is the output terminal's width and height, or p.Width by 24.
func outSize(p Profile) (w, h int) {
	if f, ok := p.Out.(*os.File); ok {
		if w, h, err := term.GetSize(int(f.Fd())); err == nil && w > 0 && h > 0 {
			return w, h
		}
	}
	return max(p.Width, 20), 24
}

// checklistFrame lays out one frame of a checklist w columns by h rows:
// title, the rows that fit (scrolled from top so the cursor row and,
// where it fits, its group's header show), then summary and keys pinned at
// the bottom. Each row is box, size, tag and label, in that order, so the
// size and tag never fall off the edge; the label is cut to what is left.
// It returns the lines and the scroll offset to keep for the next frame.
func checklistFrame(p Profile, title string, rows []Check, cur, top, w, h int, summary func([]Check) string) ([]string, int) {
	dw, tw := 0, 0
	for _, r := range rows {
		if !r.Header {
			dw = max(dw, visibleWidth(r.Detail))
			tw = max(tw, visibleWidth(r.Tag))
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
	var body []string
	at := -1  // body line of the cursor row
	head := 0 // body line of the cursor row's header
	for i, r := range rows {
		if r.Header {
			if i > 0 {
				body = append(body, "")
			}
			if i < cur {
				head = len(body)
			}
			body = append(body, Cut("  "+r.Label, w-1))
			continue
		}
		mark := "  "
		if i == cur {
			mark = p.Mark("pick") + " "
			at = len(body)
		}
		line := "  " + mark + box(r.Checked) + " " + strings.Repeat(" ", dw-visibleWidth(r.Detail)) + r.Detail
		if tw > 0 {
			line += "  " + p.Paint(r.TagColor, r.Tag) + strings.Repeat(" ", tw-visibleWidth(r.Tag))
		}
		label := Cut(r.Label, max(w-1-visibleWidth(line)-2, 8))
		if i == cur {
			label = p.Highlight(label)
		}
		body = append(body, line+"  "+label)
	}
	keys := "↑↓ move   space tick   a tick auto   n none   enter go   q quit"
	if !p.Unicode {
		keys = "up/down move   space tick   a tick auto   n none   enter go   q quit"
	}
	foot := []string{""}
	if summary != nil {
		foot = append(foot, Cut("  "+summary(rows), w-1))
	}
	foot = append(foot, Cut("  "+p.Paint(Palette.Muted, keys), w-1))
	room := max(h-2-len(foot), 1)
	if len(body) <= room {
		top = 0
	} else {
		if at >= 0 && at >= top+room {
			top = at - room + 1
		}
		if at >= 0 && at < top {
			top = at
		}
		if at >= 0 && head < top && at-head < room {
			top = head
		}
		top = min(max(top, 0), len(body)-room)
	}
	out := []string{Cut("  "+title, w-1), ""}
	shown := body[top:min(top+room, len(body))]
	out = append(out, shown...)
	for len(out) < h-len(foot) {
		out = append(out, "")
	}
	return append(out, foot...), top
}
